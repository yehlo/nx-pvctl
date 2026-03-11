# nx-pvctl — Technical Deep Dive

This document explains *how* `nx-pvctl` works internally. It is aimed at developers who want to extend the tool, debug an edge case, or adapt the approach for a use case not currently supported.

---

## Table of Contents

1. [Why This Works: The Core Insight](#1-why-this-works-the-core-insight)
2. [The Shared-Nutanix Constraint](#2-the-shared-nutanix-constraint)
3. [Nutanix CSI PV Anatomy](#3-nutanix-csi-pv-anatomy)
4. [The volumeHandle Format](#4-the-volumehandle-format)
5. [Mode Detection](#5-mode-detection)
6. [Credential Resolution](#6-credential-resolution)
7. [The Execution Pipeline](#7-the-execution-pipeline)
8. [PV Reconstruction in Detail](#8-pv-reconstruction-in-detail)
9. [Nutanix API Layer](#9-nutanix-api-layer)
10. [Package Architecture](#10-package-architecture)
11. [Adding a New Use Case](#11-adding-a-new-use-case)

---

## 1. Why This Works: The Core Insight

A Kubernetes `PersistentVolume` backed by the Nutanix CSI is, at its core, a **pointer** to a Nutanix VolumeGroup. The PV object in `etcd` describes:

- *Which* VolumeGroup (UUID in `volumeHandle`)
- *How* to locate it (PE/PC cluster UUIDs in `nodeAffinity`)
- *How* the CSI should interpret it (mode-specific attributes in `volumeAttributes`)

The actual block data lives entirely inside Nutanix — the PV object holds no data itself. This means:

```mermaid
graph LR
    subgraph Kubernetes etcd
        PV["PersistentVolume<br>──────────────<br>volumeHandle: NutanixVolumes-abc123<br>nodeAffinity: pe-uuid=..."]
    end
    subgraph Nutanix
        VG["VolumeGroup abc123<br>──────────────<br>Actual block data<br>Virtual disks"]
    end
    PV -- "points to" --> VG
```

If the PV object is deleted but the VolumeGroup is not (because `reclaimPolicy: Retain`), the data survives. If a new PV object is created that correctly references the same VolumeGroup, Kubernetes and the CSI driver treat it as if nothing changed.

`nx-pvctl` exploits this: it rebuilds the PV descriptor correctly for any target CSI configuration, without touching the underlying storage at all.

This works because the Nutanix CSI stores **no ownership state** inside Nutanix itself. There are no locks, claims, or access control entries on the VolumeGroup that prevent a second Kubernetes cluster from referencing it. Ownership is encoded entirely in the Kubernetes PV object.

---

## 2. The Shared-Nutanix Constraint

> **No data is ever replicated. Both the source and target Kubernetes clusters must share the same Nutanix storage backend.**

Because the tool only rewrites PV metadata, it can only work when both clusters have access to the same physical VolumeGroup. The VG stays exactly where it is — only its Kubernetes representation changes.

```mermaid
graph TB
    subgraph "✅ Supported topology"
        K1["K8s Cluster A<br>(PC mode)"]
        K2["K8s Cluster B<br>(PE mode)"]
        PE1[("Nutanix PE<br>(shared)")]
        K1 -- "old PV references" --> PE1
        K2 -- "new PV references" --> PE1
    end

    subgraph "❌ Not supported — different backends"
        K3["K8s Cluster A"]
        K4["K8s Cluster B"]
        PE2[("Nutanix PE 1")]
        PE3[("Nutanix PE 2")]
        K3 --> PE2
        K4 --> PE3
        PE2 -. "no cross-cluster<br>data movement" .- PE3
    end
```

The `migrate` command moves a PV's Kubernetes representation from one cluster to another — but the VolumeGroup never moves. If the target cluster cannot reach the same Nutanix PE as the source, the migrated PV will simply not work.

This also means `migrate` is safe from a storage perspective: at no point during the operation is there a risk of data loss through the migration itself. The worst outcome is a PV that fails to attach, not lost data.

---

## 3. Nutanix CSI PV Anatomy

A Nutanix CSI PV has three CSI-specific structures: `spec.csi`, `spec.nodeAffinity`, and the `volumeAttributes` map inside `spec.csi`. These differ between PC and PE mode. See the [Nutanix CSI Driver documentation](https://portal.nutanix.com/page/documents/details?targetId=CSI-Volume-Driver-v3_6:CSI-Volume-Driver-v3_6) for the authoritative field reference.

**PC mode:**

```yaml
spec:
  csi:
    driver: csi.nutanix.com
    # Plain VG UUID — no suffix
    volumeHandle: "NutanixVolumes-<vg-uuid>"
    volumeAttributes:
      # PE cluster UUID that owns the VolumeGroup
      peClusterRef: "<pe-uuid>"
      # Comma-separated UUIDs of the vDisk(s) backing this volume
      hypervisorAttachedDiskUUIDs: "<disk-uuid-1>,<disk-uuid-2>"
      # Identity of the active CSI provisioner (from the csi-nutanix-com lease)
      storage.kubernetes.io/csiProvisionerIdentity: "<lease-holder>"
      description: "PVC:<pvc-name>,Namespace:<ns>,..."
  nodeAffinity:
    required:
      nodeSelectorTerms:
        - matchExpressions:
            - key: csi.nutanix.com/prism-element-uuid
              operator: In
              values: ["<pe-uuid>"]
            # PC mode includes the Prism Central UUID as well
            - key: csi.nutanix.com/prism-central-uuid
              operator: In
              values: ["<pc-uuid>"]
```

**PE mode:**

```yaml
spec:
  csi:
    driver: csi.nutanix.com
    # VG UUID + base64url-encoded cluster fingerprint suffix (see section 4)
    volumeHandle: "NutanixVolumes-<vg-uuid>#<b64-suffix>"
    volumeAttributes:
      # PE-mode marker — its presence is how nx-pvctl detects PE mode
      isVolDeployedUsingUnifiedCSIDriver: "true"
      hypervisorAttachedDiskUUIDs: "<disk-uuid-1>,<disk-uuid-2>"
      storage.kubernetes.io/csiProvisionerIdentity: "<lease-holder>"
      # Description includes K8sClusterID (kube-system namespace UID) in PE mode
      description: "K8sClusterID:<kube-sys-uid>,CSIVersion:v3.6.0,DeploymentType:non-bare-metal,PVC:<pvc-name>,Namespace:<ns>"
  nodeAffinity:
    required:
      nodeSelectorTerms:
        - matchExpressions:
            - key: csi.nutanix.com/prism-element-uuid
              operator: In
              values: ["<pe-uuid>"]
            # No prism-central-uuid in PE mode
```

**Detecting mode from an existing PV:** The presence of `isVolDeployedUsingUnifiedCSIDriver` in `volumeAttributes` is the canonical PE mode marker (`transform.IsPEModePV()`). Its absence means PC mode. This is the signal used by the `convert` command to determine which mode a PV was created in, independent of the current cluster configuration.

---

## 4. The volumeHandle Format

The `volumeHandle` is the single most critical field — it is what the CSI driver uses to look up the VolumeGroup on Nutanix.

**Encoding example:**

```
PE cluster UUID:      0006384e-e512-f373-5e8e-7cc2558da53c
                                                   ↑
                               last segment: 7cc2558da53c
                               last 6 chars:     8da53c

JSON payload:   {"v":1,"e":["8da53c"]}
Base64url:      eyJ2IjoxLCJlIjpbIjhkYTUzYyJdfQ

Final handle:   NutanixVolumes-<vg-uuid>#eyJ2IjoxLCJlIjpbIjhkYTUzYyJdfQ
```

This is implemented in `internal/transform/handle.go`:

| Function | Purpose |
|----------|---------|
| `ParseVolumeHandle` | Splits on `#`, base64-decodes suffix, unmarshals JSON, returns `VolumeHandle{VolumeGroupUUID, PESuffix}` |
| `EncodePESuffix` | Extracts last 6 hex chars from PE UUID, builds JSON, base64url-encodes (no padding) |
| `BuildVolumeHandlePC` | Returns `NutanixVolumes-<vg-uuid>` |
| `BuildVolumeHandlePE` | Returns `NutanixVolumes-<vg-uuid>#<encoded-suffix>` |

**Why a 6-char hash instead of the full UUID?** The `e` (endpoints) array in the JSON payload likely supports multiple PE clusters in multi-PE topology deployments. The 6-char short form is a fingerprint — unambiguous for a single PE, and supplemented by the full `prism-element-uuid` nodeAffinity in multi-PE setups.

> **Note:** The `volumeHandle` suffix encoding has been reverse-engineered by inspecting live PVs and decoding the base64 suffix. It has not been confirmed with Nutanix support. If you observe a different suffix format in your installation, please open an issue. See also the [disclaimer in the README](../README.md#nx-pvctl).

---

## 5. Mode Detection

The CSI mode on a cluster is stored in the `ntnx-init-configmap` ConfigMap in the `nutanix-system` namespace. See the [Nutanix CSI Helm configuration reference](https://portal.nutanix.com/page/documents/details?targetId=CSI-Volume-Driver-v3_6:CSI-Volume-Driver-v3_6) for a full list of configmap keys.

**PC mode** — `usePC: "true"`:

```yaml
# nutanix-system/ntnx-init-configmap
data:
  usePC: "true"          # CSI connects via Prism Central
```

Credentials are read from `ntnx-secret-pc` (a single secret pointing at the PC endpoint).

**PE mode** — `usePC: "false"` (or key absent):

```yaml
# nutanix-system/ntnx-init-configmap
data:
  usePC: "false"         # CSI connects directly to Prism Element
  usePETopology: "true"  # Multiple PE clusters may be registered; each has its own pe-secret-N
```

Credentials are read from one or more `pe-secret-N` secrets (one per registered PE cluster).

`internal/k8s/csi.go` implements `GetInitConfig()` and `GetMode()`.

**Important for `convert`:** The tool reads the *current* state of `ntnx-init-configmap` to determine the target mode. This means the CSI switch (Helm upgrade with new `usePC` value + pod restart) must happen **before** running `convert`. The tool answers "what mode is the cluster in now?" not "what mode was it in before?".

**For `migrate`:** Both source and target modes are read independently from their respective clusters. A cross-mode migration (PC cluster → PE cluster) is handled identically to a same-mode migration — the transform layer simply constructs the PV for whichever mode `TargetMode` is set to.

---

## 6. Credential Resolution

Nutanix API credentials are read from the same Kubernetes secrets the CSI driver uses — no additional configuration is needed.

```mermaid
flowchart TD
    K8S["nutanix-system namespace"]

    K8S --> S1["ntnx-secret-pc<br>data.key"]
    K8S --> S2["pe-secret-0<br>data.key"]
    K8S --> S3["pe-secret-1<br>data.key"]

    S1 --> P1["Parse: endpoint:port:user:pass<br>(SplitN 4 — password may contain colons)"]
    S2 --> P2["Parse: endpoint:port:user:pass"]
    S3 --> P3["Parse: endpoint:port:user:pass"]

    P1 -- "usePC=true" --> PC["PCClient<br>https://pc:9440"]

    P2 --> PROBE{"--pe-credential-secret<br>specified?"}
    P3 --> PROBE
    PROBE -- "Yes: use named secret" --> PE["PEClient<br>https://pe:9440"]
    PROBE -- "No: probe each pe-secret-N<br>match prism-element-uuid<br>from source PV" --> PE
```

The `data.key` field format is `<endpoint>:<port>:<username>:<password>`. Passwords may contain colons, so `strings.SplitN(raw, ":", 4)` is used to split at most into 4 parts. Implemented in `ParseSecretKey()` in `internal/k8s/csi.go`.

**Multi-PE credential selection** is implemented in `nutanix.NewClientForPEUUID()`. If `--pe-credential-secret` is provided, that secret is used directly. Otherwise, the function iterates all `pe-secret-N` secrets, creates a candidate `peClient` for each, and calls `GetCluster(peUUID)` to test whether that credential can reach the correct PE. The first match wins. This avoids requiring operators to know which credential corresponds to which PE in a multi-cluster setup.

---

## 7. The Execution Pipeline

All three commands (`migrate`, `convert`, `import`) share a single execution pipeline in `internal/workflow/workflow.go`. The commands are thin wrappers that assemble `workflow.Options` and call `workflow.Run()`.

```mermaid
flowchart TD
    Start([Start]) --> A

    A["1. Resolve VG UUID<br> migrate/convert: parse volumeHandle<br> import: --vg-uuid flag"]
    A --> B["2. Verify VG exists<br>NutanixClient.GetVolumeGroup<br>Fast-fail if UUID wrong or unreachable"]
    B --> C{import<br>or migrate/convert?}

    C -- "migrate/convert<br>without --clone" --> D["3a. Patch source PV<br>reclaimPolicy: Retain<br>⚠️ First write — prevents VG deletion<br>if old PV is GC'd"]
    C -- "migrate/convert<br>with --clone" --> E["3b. Check active pods<br>warn if PVC in use"]
    C -- "import" --> F

    D --> F["4. Fetch disk UUIDs<br>ListVolumeDisks → hypervisorAttachedDiskUUIDs"]
    E --> G["5. Clone VG<br>CloneVolumeGroup → poll task → new VG UUID<br>Fetch disk UUIDs from clone"]
    G --> H{--unmount?}
    H -- Yes --> I["Detach all VMs<br>ListVMAttachments + DetachVM each"]
    H -- No --> F
    I --> F

    F --> J["6. Build new PV spec<br>transform.RebuildPV / RebuildFromImport<br>Apply mode-specific fields"]
    J --> K{--dry-run?}

    K -- Yes --> L["Print YAML to stdout<br>No further writes"]
    K -- No --> M{--yes?}
    M -- No --> N["Show YAML<br>Prompt: Apply? y/N"]
    M -- Yes --> O
    N -- "confirmed" --> O

    O["7. Apply PV<br>k8s.CreatePV on target cluster"]
    O --> P{PVC flags set?}
    P -- No --> Done
    P -- Yes --> Q["8. Bind PVC<br>See PVC binding logic below"]
    Q --> R{Workloads<br>were scaled down?}
    R -- No --> Done([Done])
    R -- Yes --> S{"--restore-workloads?"}
    S -- Yes --> T["Scale workloads back to<br>previous replica counts"]
    S -- No --> U["Prompt: restore? y/N"]
    U -- confirmed --> T
    U -- declined --> V["Print reminder to<br>scale up manually"]
    T --> Done
    V --> Done
    L --> Done
```

### PVC binding logic

`spec.volumeName` is immutable in Kubernetes — it cannot be changed via a patch or update once set. This means that whenever a PVC needs to be repointed to a different PV, the only safe approach is to delete and recreate it. `k8s.RecreatePVCWithVolumeName()` in `internal/k8s/pvc.go` handles this:

1. Fetches the existing PVC and deep-copies it.
2. Clears server-managed fields (`ResourceVersion`, `UID`, `Generation`, `CreationTimestamp`, `Status`).
3. Sets `Spec.VolumeName` to the new PV name.
4. Deletes the original PVC and polls up to 30 s for it to disappear (guards against finalizer delays on pending PVCs).
5. Creates the clean copy.

The recreated PVC YAML is always printed to stdout (unless the user provided a `--pvc-manifest` file, in which case they already know its contents).

**Workload scale-down** is wired into the binding path when `--replace-pvc` is set and the PVC is actively mounted by pods. `k8s.ScaleDownWorkloadsForPVC()` walks each pod's owner-reference chain to its top-level controller (StatefulSet or Deployment), records its current `spec.replicas`, then patches it to 0. Bare pods (no controller) are deleted directly. Their previous replica counts are returned as `[]*k8s.ScaledWorkload` and stored in `workflow.Options.ScaledWorkloads`.

After the full operation (PV applied, PVC rebound), `Run()` checks `ScaledWorkloads` and prompts for restore. `k8s.ScaleUpWorkloads()` then patches each controller back to its recorded `Previous` count. Bare pods are skipped (they cannot be restored from a replica count).

### How `migrate` differs from `convert`

| | `migrate` | `convert` | `import` |
|---|---|---|---|
| Source k8s client | `--source-context` | `--context` | `--context` |
| Target k8s client | `--target-context` | Same as source | Same as source |
| Source PV | Read from source cluster | Read from same cluster | None — VG UUID provided directly |
| Mode detection | Source: from source PV; Target: from target `ntnx-init-configmap` | Source: `IsPEModePV()`; Target: same cluster `ntnx-init-configmap` | Target: from target `ntnx-init-configmap` |
| Nutanix client | Built from **source** cluster secrets | Built from same cluster secrets | Built from target cluster secrets |
| Capacity | Preserved from source PV | Preserved from source PV | Fetched from Nutanix API (`vg.SizeBytes`) |

---

## 8. PV Reconstruction in Detail

`internal/transform/pv.go` → `RebuildPV()` constructs a new PV from a source PV and `RebuildOptions`.

### Fields preserved vs regenerated

```mermaid
graph LR
    subgraph Source PV
        S1[spec.capacity]
        S2[spec.accessModes]
        S3[spec.storageClassName]
        S4[spec.volumeMode]
        S5[spec.csi.fsType]
        S6[spec.csi.volumeHandle]
        S7[spec.csi.volumeAttributes]
        S8[spec.nodeAffinity]
        S9[metadata.name]
        S10[metadata.annotations<br>finalizers]
    end

    subgraph New PV
        N1[spec.capacity ✓]
        N2[spec.accessModes ✓]
        N3[spec.storageClassName ✓]
        N4[spec.volumeMode ✓]
        N5[spec.csi.fsType ✓]
        N6[spec.csi.volumeHandle 🔄 rebuilt]
        N7[spec.csi.volumeAttributes 🔄 rebuilt]
        N8[spec.nodeAffinity 🔄 rebuilt]
        N9[metadata.name 🔄 --pv-name flag]
        N10[metadata.annotations<br>finalizers 🔄 hardcoded]
    end

    S1 --> N1
    S2 --> N2
    S3 --> N3
    S4 --> N4
    S5 --> N5
    S6 -. "VG UUID extracted,<br>handle rebuilt for<br>target mode" .-> N6
    S7 -. "mode-specific<br>fields rebuilt" .-> N7
    S8 -. "cluster UUIDs<br>extracted, affinity<br>rebuilt for target" .-> N8
```

### Mode-specific field construction

| Field | PE mode | PC mode |
|-------|---------|---------|
| `spec.csi.volumeHandle` | `NutanixVolumes-<vg-uuid>#<b64-suffix>` | `NutanixVolumes-<vg-uuid>` |
| `isVolDeployedUsingUnifiedCSIDriver` | `"true"` | absent |
| `peClusterRef` | absent | `<pe-uuid>` |
| `hypervisorAttachedDiskUUIDs` | fetched from Nutanix API | fetched from Nutanix API |
| `description` prefix | `K8sClusterID:<kube-sys-uid>,CSIVersion:v3.6.0,DeploymentType:...` | _(none — starts with `PVC:...`)_ |
| `nodeAffinity` labels | `prism-element-uuid` only | `prism-element-uuid` + `prism-central-uuid` |

### Where cluster UUIDs come from

Handled in `cmd/common.go` → `resolvePEAndPCUUIDs()`:

```mermaid
flowchart TD
    SRC[Source PV]
    SRC --> PEQ{peClusterRef<br>in volumeAttributes?}
    PEQ -- Yes --> PEV["PE UUID = peClusterRef<br>(PC-mode source PV)"]
    PEQ -- No --> PEA["PE UUID = prism-element-uuid<br>from nodeAffinity<br>(PE-mode source PV)"]

    TGT{Target mode?}
    PEV --> TGT
    PEA --> TGT

    TGT -- PE --> DONE1["Done — PE UUID only needed"]
    TGT -- PC --> PCQ{Source was<br>also PC?}
    PCQ -- Yes --> PCA["PC UUID = prism-central-uuid<br>from source PV nodeAffinity"]
    PCQ -- No --> PCN["PC UUID = GetCluster()<br>via target Nutanix PC API"]
```

### The `csiProvisionerIdentity` attribute

This value is the `holderIdentity` of the `csi-nutanix-com` lease in `nutanix-system`. It is the cluster-unique identity of the active CSI provisioner. `nx-pvctl` reads it from the live lease so it always reflects the current provisioner, which is required for the reconstructed PV to be recognised by the running CSI.

---

## 9. Nutanix API Layer

### The `nutanix.Client` Interface

All Nutanix operations go through a single `Client` interface in `internal/nutanix/interface.go`. The concrete implementation is selected at startup based on the CSI mode detected from `ntnx-init-configmap`:

```mermaid
flowchart LR
    cli["nx-pvctl"]
    cli --> peClient["peClient<br>PE mode"]
    cli --> pcClient["pcClient<br>PC mode"]
    peClient --> v2rest["Prism v2 REST<br>https://pe:9440"]
    pcClient --> v4sdk["Nutanix v4 SDK<br>https://pc:9440"]
    pcClient -. "clone only" .-> v2clone["v2 REST<br>https://pc:9440"]
```

**Why v2 REST for PE mode?**
Prism Element does not expose the Nutanix v4 API gateway — that surface is only available on Prism Central. PE exposes the v2 REST API directly at `/PrismGateway/services/rest/v2.0/`. Using the v2 REST API for all PE operations is the only viable approach when there is no PC in the picture. See the [Nutanix v2 API reference](https://www.nutanix.dev/api_references/prism-v2-0/) for endpoint details.

**Why v4 SDK for PC mode?**
When talking to Prism Central, the v4 API gateway is available and Nutanix provides typed Go SDK clients (`volumes-go-client/v4`, `clustermgmt-go-client/v4`). The v4 SDK is Nutanix's strategic API direction and provides stronger typing and better error semantics than raw HTTP. See the [Nutanix v4 API reference](https://www.nutanix.dev/api_references/prism-central-v4/) and the [Go SDK on GitHub](https://github.com/nutanix/ntnx-api-golang-clients).

**Clone exception (v2 fallback for PC mode):**
As of `volumes-go-client/v4` v4.2.1, `CloneVolumeGroup` is not available in the v4 volumes SDK. The v4 API gateway on Prism Central proxies v2 calls, so the same v2 clone endpoint works whether the tool is addressing PE or PC directly. `pc_client.go` embeds a small `v2Cloner` alongside the v4 SDK clients for this one operation.

### Async task polling

Clone and detach operations on the Prism v2 API are asynchronous. The API returns a `task_uuid` immediately. Both `peClient` and `pcClient` then poll `GET /tasks/{uuid}` every 3 seconds:

```mermaid
sequenceDiagram
    participant nx as nx-pvctl
    participant ntnx as Nutanix API

    nx->>ntnx: POST /volume_groups/{uuid}/clone
    ntnx-->>nx: {"task_uuid": "xyz"}

    loop Every 3s (max 5 min)
        nx->>ntnx: GET /tasks/xyz
        ntnx-->>nx: {"status": "RUNNING"}
    end

    nx->>ntnx: GET /tasks/xyz
    ntnx-->>nx: {"status": "SUCCEEDED", "entity_list": [{"entity_type": "VolumeGroup", "uuid": "new-uuid"}]}
    nx->>nx: return "new-uuid"
```

### Why v2 REST for clone in PC mode?

As of Nutanix CSI v3.6.0 and `volumes-go-client/v4` v4.2.1, the `CloneVolumeGroup` operation is not available in the v4 volumes SDK. The v4 API gateway on Prism Central proxies v2 calls, so the same v2 endpoint works whether the tool is talking to PE or PC. This is why `pc_client.go` embeds a `v2Cloner` struct alongside the v4 SDK clients.

### v4 SDK field names

The v4 SDK model field names differ from the v2 JSON field names and use pointers for optional fields:

| v2 JSON field | v4 SDK field | Type |
|---|---|---|
| `uuid` (VolumeGroup) | `ExtId` | `*string` |
| `name` | `Name` | `*string` |
| `vm_uuid` (attachment) | `ExtId` (on `VmAttachment`) | `*string` |
| `disk_size_bytes` | `DiskSizeBytes` | `*int64` |

Always check these against the SDK version before upgrading — field names have changed between SDK releases.

---

## 10. Package Architecture

**`cmd/`** — CLI entry points. `root.go` defines global flags. `common.go` resolves Nutanix and Kubernetes clients. `migrate.go`, `convert.go`, and `import.go` parse command-specific flags, assemble `workflow.Options`, and call `workflow.Run()`.

**`internal/workflow/`** — The shared execution pipeline. `workflow.go` implements `Run()`, which drives VG verification, reclaim policy patching, optional cloning, PV construction, dry-run gating, user confirmation, PV application, and PVC binding. All three commands funnel through here.

**`internal/k8s/`** — Kubernetes interactions: PV and PVC CRUD (`pv.go`, `pvc.go`), CSI mode detection from `ntnx-init-configmap`, credential reading from `pe-secret-N` / `ntnx-secret-pc`, lease lookup, and `kube-system` UID retrieval (`csi.go`). `pvc.go` also contains the workload scale management functions — `ScaleDownWorkloadsForPVC`, `ScaleUpWorkloads`, and the `ScaledWorkload` struct — which record previous replica counts before scaling to 0 so they can be restored later.

**`internal/nutanix/`** — Nutanix API layer. `interface.go` defines the `Client` interface and shared models. `pe_client.go` implements it via Prism v2 REST. `pc_client.go` implements it via the v4 Go SDK with a v2 fallback for cloning. `factory.go` selects the right implementation based on CSI mode.

**`internal/transform/`** — Pure data transformation. `handle.go` parses and builds `volumeHandle` strings including the PE base64 suffix. `pv.go` reconstructs full PV specs for any target mode from a source PV or import parameters.

`cmd` and `internal/workflow` are the only packages that assemble the others. `internal/nutanix`, `internal/k8s`, and `internal/transform` are kept pure and do not import each other — `nutanix` has no knowledge of Kubernetes objects and `transform` has no knowledge of the Nutanix API. There are no import cycles: `pe_client.go` and `pc_client.go` live in the same `nutanix` package as the `Client` interface they implement.

---

## 11. Adding a New Use Case

### Support for `NutanixFiles` (RWX volumes)

NutanixFiles volumes use `storageType: NutanixFiles` in the StorageClass and have a completely different `volumeHandle` format and `volumeAttributes`. To add support:

1. Inspect a live NutanixFiles PV to understand its handle format, attributes, and nodeAffinity.
2. Add `IsFilesModePV(pv)` detector in `transform/pv.go`.
3. Add `BuildVolumeHandleFiles(...)` in `transform/handle.go`.
4. Extend `RebuildPV()` with a `"Files"` branch in `transform/pv.go`.
5. Add Nutanix API calls for NutanixFiles VGs in the client layer (likely a different v2/v4 endpoint namespace).

### Storage-layer data migration

`nx-pvctl` explicitly does not copy data. If you need to move a VolumeGroup to a different Nutanix cluster (e.g. cross-datacenter migration), the data copy must be performed at the Nutanix layer first. Once the VG exists on the target PE, `nx-pvctl` can then create the corresponding PV. Possible approaches for the Nutanix-side copy:

- **Nutanix disaster recovery / protection domains**: replicate VGs to a remote site via Prism, then use `nx-pvctl import` on the target cluster.
- **pv-migrate**: if Kubernetes-level data copy is acceptable, [pv-migrate](https://github.com/utkuozdemir/pv-migrate) can copy volume contents between PVCs while both clusters have network connectivity.
- **Manual snapshot + restore**: take a Nutanix VG snapshot, restore it to the target PE, then import via `nx-pvctl`.

### Kubernetes in-cluster mode

The current client builder always reads from a kubeconfig file. To support running inside a pod:

```go
import "k8s.io/client-go/rest"

func NewInClusterClient() (kubernetes.Interface, error) {
    cfg, err := rest.InClusterConfig()
    if err != nil {
        return nil, err
    }
    return kubernetes.NewForConfig(cfg)
}
```

Add a `--in-cluster` flag to `root.go` and branch accordingly in `NewClient()`.

### Rollback / undo

There is currently no rollback. To add one:

1. Before any write, serialise the current state of the source PV and any PVC to a local file (e.g. `~/.nx-pvctl/rollback-<timestamp>.yaml`).
2. Add an `nx-pvctl undo --rollback-file <file>` command that replays the inverse: delete the created PV, restore the PVC to its previous state, patch the source PV `reclaimPolicy` back to `Delete`.

### Batch mode

Batch processing is planned for the `migrate` and `convert` commands. The intended flag surface:

- `--namespace <ns>` — process all Nutanix CSI PVs whose claim lives in the given namespace
- `--label-selector <selector>` — filter by PV label
- `--statefulset <name>` — process all PVs claimed by a specific StatefulSet

The implementation will live in `internal/workflow/batch.go` as `RunBatch()`, which iterates resolved PVs and calls `workflow.Run()` for each. Key design decisions:

- Interactive prompts are not viable in batch mode — `--yes`, `--allow-pod-disruption`, and `--restore-workloads` should be passed explicitly.
- Default behaviour is to stop on the first error (`--continue-on-error` to override).
- `import` is excluded from batch mode — it requires per-VG UUIDs that cannot be automatically resolved.
