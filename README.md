# nx-pvctl

A CLI tool for Kubernetes operators to **migrate, convert, and import Nutanix CSI-backed PersistentVolumes without copying underlying data**.

`nx-pvctl` reconstructs Kubernetes `PersistentVolume` objects that reference existing Nutanix VolumeGroups, enabling:

- **Migration** of PVs across Kubernetes clusters that share the same Nutanix infrastructure
- **Mode conversion** between Prism Central (PC) and Prism Element (PE) CSI deployment modes on the same cluster
- **Import** of existing Nutanix VolumeGroups that have no current Kubernetes PV (e.g. from deleted clusters or manual VGs)

> [!CAUTION]
> This tool manipulates the relationship between Kubernetes storage objects and Nutanix VolumeGroups. Incorrect use can result in data inaccessibility or orphaned storage. Always test in a non-production environment first and take Nutanix-level snapshots before running any operation.

> **⚠️ Reverse-engineered behaviour.** The internal PV field formats — especially the `volumeHandle` suffix encoding and the `description` field structure — have been determined by inspecting live PVs from a Nutanix CSI v3.6.0 installation. This behaviour has not been verified with Nutanix support and may differ in other CSI versions or configurations. Treat all dry-run output as a best-effort approximation and validate it against your own cluster before applying.

---

## Table of Contents

- [The Fundamental Constraint](#the-fundamental-constraint)
- [Background](#background)
- [How It Works](#how-it-works)
- [Tested Configuration](#tested-configuration)
- [Requirements](#requirements)
- [Installation](#installation)
- [Usage](#usage)
  - [migrate](#migrate)
  - [convert](#convert)
  - [import](#import)
  - [Global Flags](#global-flags)
- [PVC Binding](#pvc-binding)
- [Safety Behaviour](#safety-behaviour)
- [PC vs PE Mode — What Changes](#pc-vs-pe-mode--what-changes)
- [Nutanix API Access](#nutanix-api-access)
- [Limitations and Known Issues](#limitations-and-known-issues)
- [Contributing](#contributing)
- [License](#license)

---

## The Fundamental Constraint

> **No data is ever replicated. The source and target Kubernetes clusters must share the same Nutanix storage backend.**

`nx-pvctl` works by rewriting PV metadata in Kubernetes — it does not move or copy any block data. The underlying Nutanix VolumeGroup remains exactly where it is. For this to work, every Kubernetes cluster involved in a migration must have network access to the **same Prism Element cluster** where the VolumeGroup physically lives.

<details>

<summary><b>Click here for a diagram of the supported topology</b></summary>

```mermaid
graph LR
    subgraph "✅ Supported"
        K1[K8s Cluster A<br>PC mode] -->|shares| N[(Nutanix PE<br>VolumeGroup)]
        K2[K8s Cluster B<br>PE mode] -->|shares| N
    end

    subgraph "❌ Not Supported"
        K3[K8s Cluster A] -->|data on| N1[(Nutanix PE 1)]
        K4[K8s Cluster B] -->|data on| N2[(Nutanix PE 2)]
        N1 -. "no cross-cluster<br>data copy" .- N2
    end
```

</details><br>

If your target cluster cannot reach the same Nutanix PE as your source, this tool cannot help — you would need a full data migration at the storage layer. We have made good experience with [pv-migrate](https://github.com/utkuozdemir/pv-migrate) for this purpose.

---

## Background

The [Nutanix CSI driver](https://portal.nutanix.com/page/documents/details?targetId=CSI-Volume-Driver-v3_6:CSI-Volume-Driver-v3_6) supports two deployment modes:

| Mode | `ntnx-init-configmap` | Description |
|------|----------------------|-------------|
| **Prism Element (PE)** | `usePC: false` | CSI talks directly to a Prism Element cluster |
| **Prism Central (PC)** | `usePC: true` | CSI talks to Prism Central, which manages one or more PE clusters |

The `volumeHandle`, `volumeAttributes`, and `nodeAffinity` of a PV differ between these two modes. Switching the CSI from one mode to the other — or migrating to a new cluster with a different mode — renders existing PVs unmanageable by the new CSI instance without manual reconstruction.

`nx-pvctl` automates this reconstruction. It reads the source PV, inspects the target cluster's CSI configuration, and produces a correctly-formed PV that the new CSI can manage. **No data is ever copied** — the new PV points at the same (or a thin-cloned) Nutanix VolumeGroup.

---

## How It Works

**Key steps:**

1. Read the source `PersistentVolume` from Kubernetes and extract the VolumeGroup UUID from `volumeHandle`.
2. Connect to Nutanix using credentials stored in `nutanix-system` secrets — no separate config needed.
3. Verify the VolumeGroup exists, fetch its disk UUIDs, and optionally create a thin clone.
4. Read `ntnx-init-configmap` on the target cluster to detect the target CSI mode.
5. Construct a new `PersistentVolume` with the correct `volumeHandle`, `volumeAttributes`, and `nodeAffinity` for the target mode.
6. After confirmation (or `--yes`), apply the PV and optionally create or bind a PVC.

<details>

<summary><b>Click here for flowchart of the migration process</b></summary>

```mermaid
flowchart TD
    A[Read source PV<br>from Kubernetes] --> B[Parse volumeHandle<br>extract VG UUID]
    B --> C[Verify VG exists<br>via Nutanix API]
    C --> D{--clone?}

    D -- No --> E[Patch source PV<br>reclaimPolicy: Retain<br>⚠️ safety guard]
    E --> F[Fetch disk UUIDs<br>from source VG]

    D -- Yes --> G[Check for<br>active pods<br>warn if running]
    G --> H[Clone VG<br>via Nutanix API<br>async task]
    H --> I[Fetch disk UUIDs<br>from cloned VG]
    I --> J{--unmount?}
    J -- Yes --> K[Detach source VG<br>from all VMs]
    K --> F
    J -- No --> F

    F --> L[Read target cluster<br>ntnx-init-configmap<br>detect CSI mode]
    L --> M[Read CSI lease<br>kube-system UID]
    M --> N[Build new PV spec<br>for target mode]
    N --> O{--dry-run?}

    O -- Yes --> P[Print YAML<br>to stdout<br>no writes made]
    O -- No --> Q{--yes?}
    Q -- No --> R[Show YAML<br>prompt confirm]
    R --> S[Apply PV<br>to target cluster]
    Q -- Yes --> S
    S --> T{PVC<br>requested?}
    T -- Yes --> U[Bind PVC<br>to new PV]
    T -- No --> V([Done])
    U --> V
    P --> V
```

</details>

---

## Tested Configuration

This tool was developed and tested against the following configuration:

**Nutanix CSI version:** `v3.6.0`

**StorageClass:**
```yaml
allowVolumeExpansion: true
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: block
parameters:
  computeAffinity: ENABLED
  csi.storage.k8s.io/fstype: ext4
  flashMode: DISABLED
  hypervisorAttached: ENABLED
  storageContainer: kubernetes
  storageType: NutanixVolumes
provisioner: csi.nutanix.com
reclaimPolicy: Delete
volumeBindingMode: WaitForFirstConsumer
```

**PE mode Helm values:**
```yaml
fsType: ext4
lvmVolume: true
ntnxInitConfigMap:
  usePC: false
  usePETopology: true
peSecrets:
  - password: <pe-password>
    prismEndPoint: <pe-endpoint>
    username: <pe-username>
```

**PC mode Helm values:**
```yaml
createPrismCentralSecret: true
fsType: ext4
lvmVolume: true
ntnxInitConfigMap:
  usePC: true
pcPassword: <pc-password>
pcSecretName: ntnx-secret-pc
pcUsername: <pc-username>
prismCentralEndPoint: <prism-central-endpoint>
```

Other `storageType` values (e.g. `NutanixFiles`) and non-block volume modes have **not** been tested.

---

## Requirements

**Both source and target Kubernetes clusters must:**
- Have the Nutanix CSI driver installed with its secrets present in `nutanix-system`
- Be backed by the **same Nutanix Prism Element cluster** (or PE clusters managed by the same PC)

**Runtime:**
- A working `kubeconfig` with access to both source and target clusters
- Network access from the machine running `nx-pvctl` to the Nutanix Prism API (port 9440)

**On the Nutanix side:**
- Credentials in the CSI secrets must have sufficient privileges to read and clone VolumeGroups (Prism admin or equivalent role)
- For `--unmount`: credentials must also allow VolumeGroup detach operations

**Build requirements:**
- Go 1.22 or later

---

## Installation

```bash
git clone https://github.com/yehlo/nx-pvctl.git
cd nx-pvctl
go build -o nx-pvctl .
```

Or install directly:

```bash
go install github.com/yehlo/nx-pvctl@latest
```

---

## Usage

### migrate

Reconstruct a PV from a source cluster onto a target cluster. Both clusters must share the same Nutanix backend. Handles PC↔PE mode conversion automatically if the clusters differ.

```
nx-pvctl migrate \
  --source-context <ctx>          \
  --source-pv <pv-name>           \
  --target-context <ctx>          \
  [--clone]                       \   # thin-clone the VolumeGroup (opt-in)
  [--unmount]                     \   # detach source VG from all VMs after clone
  [--pv-name <name>]              \   # default: <source-pv>-migrated
  [--pvc-name <name>]             \
  [--pvc-namespace <ns>]          \
  [--pvc-manifest <file>]         \
  [--replace-pvc]                 \   # delete and recreate PVC if already bound
  [--allow-pod-disruption]        \   # skip scale-down confirmation (requires --replace-pvc)
  [--restore-workloads]           \   # auto scale back up after operation completes
  [--dry-run]                     \
  [--yes / -y]
```

**Example — same-mode migration, no data copy:**
```bash
nx-pvctl migrate \
  --source-context prod-cluster \
  --source-pv pvc-4e07dddb-7b27-4df6-a2e3-70823cd8fc49 \
  --target-context dr-cluster \
  --pvc-name prometheus-db \
  --pvc-namespace monitoring
```

**Example — PC→PE migration with VG clone:**
```bash
nx-pvctl migrate \
  --source-context pc-cluster \
  --source-pv pvc-4e07dddb-7b27-4df6-a2e3-70823cd8fc49 \
  --target-context pe-cluster \
  --clone \
  --unmount \
  --dry-run   # preview first
```

---

### convert

Perform a PC↔PE mode switch on the **same cluster**. The target mode is detected automatically from `ntnx-init-configmap` — switch the CSI first, then run `convert` to reconstruct the affected PVs.

```
nx-pvctl convert \
  --context <ctx>                 \
  --pv <pv-name>                  \
  [--clone]                       \
  [--unmount]                     \
  [--pv-name <name>]              \   # default: <pv>-converted
  [--pvc-name <name>]             \
  [--pvc-namespace <ns>]          \
  [--pvc-manifest <file>]         \
  [--replace-pvc]                 \
  [--allow-pod-disruption]        \
  [--restore-workloads]           \
  [--dry-run]                     \
  [--yes / -y]
```

**Example — convert after switching CSI from PC to PE mode:**
```bash
# 1. Switch the CSI (update ntnx-init-configmap / reinstall Helm chart with usePC: false)
# 2. Convert each existing PV:
nx-pvctl convert \
  --context mycluster \
  --pv pvc-910f585a-43a9-4269-481a-ac818a41e295 \
  --dry-run
```

> **Note:** The source PV and the newly created PV will temporarily co-exist. Once you have verified the new PV works, delete the old one. It will be patched to `reclaimPolicy: Retain` first, so Nutanix will not destroy the underlying VolumeGroup.

---

### import

Import a Nutanix VolumeGroup that has no existing Kubernetes PV (e.g. from a deleted cluster, a DR restore, or a manually created VG). Capacity is fetched directly from the Nutanix API.

```
nx-pvctl import \
  --context <ctx>                       \
  --vg-uuid <uuid>                      \   # Nutanix VolumeGroup UUID
  --pe-cluster-uuid <uuid>              \   # Prism Element cluster UUID
  --pv-name <name>                      \
  [--storage-class <name>]              \   # default: block
  [--access-mode <RWO|...>]             \   # default: ReadWriteOnce
  [--volume-mode <Filesystem|Block>]    \   # default: Filesystem
  [--fs-type <ext4|xfs|...>]            \   # default: ext4
  [--pvc-name <name>]                   \
  [--pvc-namespace <ns>]                \
  [--pvc-manifest <file>]               \
  [--replace-pvc]                       \
  [--dry-run]                           \
  [--yes / -y]
```

**Example:**
```bash
nx-pvctl import \
  --context mycluster \
  --vg-uuid 910f585a-43a9-4269-481a-ac818a41e295 \
  --pe-cluster-uuid 0006384e-e512-f373-5e8e-7cc2558da53c \
  --pv-name recovered-prometheus-db \
  --pvc-name prometheus-db \
  --pvc-namespace monitoring
```

---

### Global Flags

Flags marked **persistent** are available on all sub-commands.

| Flag | Default | Description |
|------|---------|-------------|
| `--kubeconfig` *(persistent)* | `~/.kube/config` | Path to kubeconfig file |
| `--pe-credential-secret` *(persistent)* | *(auto-probe)* | Name of the Kubernetes Secret holding PE credentials; skips auto-probing in multi-PE setups |
| `--pe-credential-secret-namespace` *(persistent)* | `nutanix-system` | Namespace of `--pe-credential-secret` |
| `--allow-pod-disruption` *(persistent)* | `false` | Skip the confirmation prompt before scaling down workloads that use the PVC being replaced (requires `--replace-pvc`) |
| `--restore-workloads` *(persistent)* | `false` | After the operation completes, automatically scale workloads back to their previous replica counts without prompting |
| `--dry-run` | `false` | Print the new PV YAML to stdout without writing anything to Kubernetes or Nutanix |
| `--yes` / `-y` | `false` | Skip the PV-apply confirmation prompt (for scripting); does **not** silence the workload scale-down or scale-up prompts — use `--allow-pod-disruption` / `--restore-workloads` for those |
| `--replace-pvc` | `false` | If the target PVC is already bound to a different PV, delete and recreate it bound to the new PV |
| `--clone` | `false` | Thin-clone the VolumeGroup before creating the new PV (opt-in) |
| `--unmount` | `false` | After cloning, detach the source VolumeGroup from all VMs at the hypervisor level (requires `--clone`) |

---

## PVC Binding

When `--pvc-name` and `--pvc-namespace` are provided (or `--pvc-manifest <file>`), `nx-pvctl` handles the following cases:

> [!NOTE]
> **`spec.volumeName` is immutable.** Kubernetes does not allow patching this field on an existing PVC. Whenever the binding needs to change, `nx-pvctl` deletes the PVC and recreates it with the correct `volumeName`. The recreated PVC YAML is always printed to stdout so you have a record of exactly what was applied.

<details>

<summary><b>Click here for flowchart of the PVC binding process</b></summary>

```mermaid
flowchart TD
    A{PVC exists?} -- No --> B[Create PVC<br>pre-bound to new PV<br>Print YAML to stdout]
    A -- Yes --> C{PVC bound?}
    C -- "Unbound / Pending<br>(volumeName empty)" --> D["Delete PVC + recreate<br>with new volumeName<br>spec.volumeName is immutable<br>Print YAML to stdout"]
    C -- Bound to new PV --> E([Already correct<br>no-op])
    C -- Bound to different PV --> F{--replace-pvc?}
    F -- No --> G([Error])
    F -- Yes --> H{Active pods?}
    H -- No --> J[Confirm unless --yes<br>Delete PVC + recreate]
    H -- Yes --> I{--allow-pod-disruption?}
    I -- No --> K[Prompt: scale down?]
    I -- Yes --> L[Scale down silently]
    K -- confirmed --> L
    L --> J
    J --> M[Print recreated PVC YAML to stdout]
```

</details>

When `--replace-pvc` is used and workloads are scaled down, the tool offers to restore them once the operation is complete:

```
The following workloads were scaled down during this operation:
  StatefulSet/prometheus (was 1 replica(s))
Scale these workloads back up to their previous replica counts? [y/N]
```

Pass `--restore-workloads` to skip this prompt and restore automatically.

---

## Safety Behaviour

`nx-pvctl` is designed to be non-destructive:

- **No data is ever replicated.** The tool repoints PV metadata — the VolumeGroup stays where it is. Without `--clone`, both the old and new PV reference the exact same blocks.

- **`reclaimPolicy: Retain` is patched automatically** on the source PV when `--clone` is *not* used. This ensures that if the old PV is later cleaned up, Kubernetes will not instruct Nutanix to delete the underlying VolumeGroup.

  When `--clone` *is* used, a new independent VG is created, so the source PV and VG are left completely untouched.

- **Never deletes or modifies Nutanix storage directly.** The tool only reads and optionally clones VolumeGroups. It never deletes VGs or modifies VG metadata — except when `--unmount` is explicitly set to detach VMs at the hypervisor level.

- **Active pod check:** When `--clone` is set, the tool checks whether any pods are currently mounting the source PVC and warns you. The clone still proceeds but data consistency during an active write is your responsibility.

- **Workload scale-down with replica preservation:** When `--replace-pvc` is used and the target PVC is mounted by running pods, the tool identifies the top-level workload controllers (StatefulSets, Deployments) and records their current replica counts before scaling to 0. Bare pods (with no controller) are deleted directly. The tool waits up to 2 minutes for all pods to terminate before proceeding.

  After the operation completes, you are prompted to restore the workloads:
  ```
  StatefulSet/prometheus (was 1 replica(s))
  Scale these workloads back up to their previous replica counts? [y/N]
  ```
  Pass `--restore-workloads` to skip this prompt and restore automatically, or `--allow-pod-disruption` to also skip the scale-down prompt. Together they enable a fully non-interactive cutover.

> [!TIP]
> This tool does not identify potential other controllers that manage these Deployments or StatefulSets. If you have other controllers that manage these workloads, you will need to scale them down manually before running the tool. Examples are things like prometheus, kafka, etc.

- **`--dry-run`** never writes to Kubernetes or calls any write-path Nutanix API. It prints the YAML of the PV (and indicates what PVC and workload changes would occur) and exits.

- **Confirmation prompts** are intentionally separated by concern:
  | Prompt | Silenced by |
  |--------|-------------|
  | Apply the new PV? | `--yes` / `-y` |
  | Scale down workloads? | `--allow-pod-disruption` |
  | Scale workloads back up? | `--restore-workloads` |

---

## PC vs PE Mode — What Changes

The following PV fields differ between PC and PE mode:

| Field | PC mode | PE mode |
|-------|---------|---------|
| `volumeHandle` | `NutanixVolumes-<vg-uuid>` | `NutanixVolumes-<vg-uuid>#<b64-suffix>` |
| `volumeAttributes.peClusterRef` | PE cluster UUID | *(absent)* |
| `volumeAttributes.isVolDeployedUsingUnifiedCSIDriver` | *(absent)* | `"true"` |
| `nodeAffinity` matchExpressions | `prism-element-uuid` + `prism-central-uuid` | `prism-element-uuid` only |
| `volumeAttributes.storage.kubernetes.io/csiProvisionerIdentity` | Target cluster's CSI lease holder | Same |
| `volumeAttributes.description` | `PVC:..., NS:...` | `K8sClusterID:..., CSIVersion:..., DeploymentType:..., PVC:..., NS:...` |

**The `#<b64-suffix>` in PE mode** encodes a JSON structure containing the last 6 hex characters of the Prism Element cluster UUID:

```
PE cluster UUID: 0006384e-e512-f373-5e8e-7cc2558da53c
Last 6 hex of last segment: 8da53c
JSON payload: {"v":1,"e":["8da53c"]}
Base64url (no padding): eyJ2IjoxLCJlIjpbIjhkYTUzYyJdfQ
Final volumeHandle: NutanixVolumes-<vg-uuid>#eyJ2IjoxLCJlIjpbIjhkYTUzYyJdfQ
```

---

## Nutanix API Access

`nx-pvctl` reads Nutanix credentials from the Kubernetes secrets already used by the CSI driver:

| Secret | Namespace | Used for |
|--------|-----------|----------|
| `pe-secret-0`, `pe-secret-1`, … | `nutanix-system` | PE mode — credentials for each Prism Element cluster |
| `ntnx-secret-pc` | `nutanix-system` | PC mode — credentials for Prism Central |

The secret `data.key` format is: `<endpoint>:<port>:<username>:<password>` (password may contain colons).

**PE mode** connects to the PE endpoint on port 9440 and uses the Prism v2 REST API for all operations (VG get, disk list, clone, VM detach, cluster info).

**PC mode** connects to the PC endpoint on port 9440 and uses:
- Nutanix v4 Go SDK (`volumes-go-client/v4`) for VG get, disk list, VM detach
- Nutanix v4 Go SDK (`clustermgmt-go-client/v4`) for cluster enumeration
- Prism v2 REST API as fallback for VG clone (not yet available in v4 SDK)

TLS certificate verification is skipped (self-signed certificates are common in Nutanix deployments).

---

## Limitations and Known Issues

- **Tested with `storageType: NutanixVolumes` (block) only.** NutanixFiles and other storage types are not supported.
- **Only the `csi.nutanix.com` driver is supported.** Non-Nutanix CSI drivers are out of scope.
- **Source and target clusters must share the same Nutanix backend.** Cross-Nutanix migrations involving data replication are out of scope.
- **The tool must run with network access to Nutanix port 9440.** This typically means running from inside the cluster network or over a VPN. (In-Cluster mode is WIP)
- **Multi-PE topology** (`usePETopology: true`) is handled automatically: the tool probes each `pe-secret-N` credential until it finds the one that can reach the PE cluster matching the source PV's `prism-element-uuid`. If auto-probing fails or you want to skip it, pass `--pe-credential-secret <secret-name>` to specify the correct secret directly.
- **The Nutanix CSI must already be reconfigured** before running `convert`. The tool reads the *current* `ntnx-init-configmap` to determine the target mode — it does not perform the CSI switch itself.
- **No rollback mechanism.** If the tool fails mid-way, you may need to clean up the partially-created PV manually.
- **PC→PE conversion requires the PE cluster UUID.** This is read from the source PV's `peClusterRef` attribute (PC mode) or `prism-element-uuid` node affinity label (PE mode). If neither is present, the operation will fail.

---

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) for development setup, code conventions, and how to submit a PR.

For a detailed explanation of how the tool works internally — the volumeHandle encoding, the execution pipeline, the Nutanix API layer, and extension points — see [docs/technical-deep-dive.md](docs/technical-deep-dive.md).

---

## License

[MIT](LICENSE)
