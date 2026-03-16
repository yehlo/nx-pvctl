// Package workflow contains the shared core logic used by all nx-pvctl commands.
package workflow

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/yaml"

	"github.com/yehlo/nx-pvctl/internal/k8s"
	ntnx "github.com/yehlo/nx-pvctl/internal/nutanix"
	"github.com/yehlo/nx-pvctl/internal/transform"
)

// Options captures all the parameters for a migrate/convert/import operation.
type Options struct {
	// Kubernetes
	SourceClient  kubernetes.Interface
	TargetClient  kubernetes.Interface
	NutanixClient ntnx.Client
	// PC-mode Nutanix client for the target (may differ from source when migrating)
	TargetNutanixClient ntnx.Client

	// Source PV (for migrate/convert commands)
	SourcePV *corev1.PersistentVolume

	// For import command: VG UUID is provided directly
	ImportVGUUID        string
	ImportPEClusterUUID string
	ImportStorageClass  string
	ImportAccessMode    string
	ImportVolumeMode    string
	ImportFSType        string

	// New PV configuration
	NewPVName string

	// Target cluster info (filled in by command logic)
	TargetMode           k8s.CSIMode
	TargetPEClusterUUID  string
	TargetPCClusterUUID  string
	TargetCSILease       string
	TargetK8sClusterID   string
	TargetCSIVersion     string
	TargetDeploymentType string

	// Behaviour flags
	Clone   bool
	Unmount bool
	DryRun  bool
	Yes     bool

	// DriverName is the expected CSI driver on the source PV (default "csi.nutanix.com").
	// Run() returns an error immediately if the source PV uses a different driver.
	DriverName string

	// PVC binding
	PVCName            string
	PVCNamespace       string
	PVCManifest        string
	ReplacePVC         bool
	AllowPodDisruption bool
	RestoreWorkloads   bool

	// DeferRestore suppresses the end-of-run scale-up prompt so a batch caller can
	// do a single restore after all PVs are processed. ScaledWorkloads is returned
	// via Result.ScaledWorkloads for the caller to aggregate.
	DeferRestore bool

	// ScaledWorkloads accumulates workloads that were scaled down during this run so that
	// Run() can offer to restore them after the operation completes.
	ScaledWorkloads []*k8s.ScaledWorkload
}

// Result holds the outcome of a workflow execution.
type Result struct {
	NewPV      *corev1.PersistentVolume
	AppliedPV  *corev1.PersistentVolume
	AppliedPVC *corev1.PersistentVolumeClaim
	// ScaledWorkloads is populated when DeferRestore is true, so the caller can
	// aggregate across multiple Run() calls and issue a single restore prompt.
	ScaledWorkloads []*k8s.ScaledWorkload
}

// Run executes the full migrate/convert/import workflow.
func Run(ctx context.Context, opts *Options) (*Result, error) {
	var (
		vgUUID       string
		diskUUIDs    string
		sourcePVName string
	)

	isImport := opts.SourcePV == nil

	// --- Validate CSI driver on source PV ---
	if !isImport && opts.SourcePV.Spec.CSI != nil {
		expectedDriver := opts.DriverName
		if expectedDriver == "" {
			expectedDriver = "csi.nutanix.com"
		}
		if opts.SourcePV.Spec.CSI.Driver != expectedDriver {
			return nil, fmt.Errorf("PV %q uses driver %q, expected %q (override with --driver-name)",
				opts.SourcePV.Name, opts.SourcePV.Spec.CSI.Driver, expectedDriver)
		}
	}

	// --- Determine VG UUID and source info ---
	if isImport {
		vgUUID = opts.ImportVGUUID
	} else {
		sourcePVName = opts.SourcePV.Name
		handle, err := transform.ParseVolumeHandle(opts.SourcePV.Spec.CSI.VolumeHandle)
		if err != nil {
			return nil, fmt.Errorf("parse source PV volumeHandle: %w", err)
		}
		vgUUID = handle.VolumeGroupUUID
	}

	// --- Verify VG exists on Nutanix ---
	fmt.Printf("Verifying VG %s exists on Nutanix...\n", vgUUID)
	vg, err := opts.NutanixClient.GetVolumeGroup(vgUUID)
	if err != nil {
		return nil, fmt.Errorf("verify VG %s: %w", vgUUID, err)
	}
	fmt.Printf("  Found VG %q (%s)\n", vg.Name, vg.UUID)

	// --- Safety: set Retain on source PV when not cloning ---
	if !isImport && !opts.Clone {
		if !opts.DryRun {
			fmt.Printf("Setting reclaimPolicy=Retain on source PV %q (safety guard)...\n", sourcePVName)
			if err := k8s.PatchReclaimPolicy(ctx, opts.SourceClient, sourcePVName, corev1.PersistentVolumeReclaimRetain); err != nil {
				return nil, fmt.Errorf("patch source PV reclaim policy: %w", err)
			}
		} else {
			fmt.Printf("[dry-run] Would patch source PV %q reclaimPolicy=Retain\n", sourcePVName)
		}
	}

	// --- Get initial disk UUIDs (from source VG before any clone) ---
	fmt.Printf("Fetching disk UUIDs for VG %s...\n", vgUUID)
	sourceDisks, err := opts.NutanixClient.ListVolumeDisks(vgUUID)
	if err != nil {
		return nil, fmt.Errorf("list disks for VG %s: %w", vgUUID, err)
	}
	diskUUIDs = joinDiskUUIDs(sourceDisks)
	fmt.Printf("  Found %d disk(s): %s\n", len(sourceDisks), diskUUIDs)

	finalVGUUID := vgUUID

	// --- Clone if requested ---
	if opts.Clone {
		// Safety check: warn if pods are still running
		if !isImport && opts.SourcePV.Spec.ClaimRef != nil {
			pods, err := k8s.ListPodsUsingPVC(ctx, opts.SourceClient,
				opts.SourcePV.Spec.ClaimRef.Namespace,
				opts.SourcePV.Spec.ClaimRef.Name)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Warning: could not check pod usage: %v\n", err)
			} else if len(pods) > 0 {
				fmt.Fprintf(os.Stderr, "Warning: PVC %s/%s is still used by pods: %s\n",
					opts.SourcePV.Spec.ClaimRef.Namespace,
					opts.SourcePV.Spec.ClaimRef.Name,
					strings.Join(pods, ", "))
				fmt.Fprintf(os.Stderr, "Clone will proceed but data consistency is not guaranteed.\n")
			}
		}

		cloneName := vg.Name + "-nx-pvctl-clone"
		if opts.NewPVName != "" {
			cloneName = opts.NewPVName
		}
		fmt.Printf("Cloning VG %s as %q...\n", vgUUID, cloneName)
		if !opts.DryRun {
			newUUID, err := opts.NutanixClient.CloneVolumeGroup(vgUUID, cloneName)
			if err != nil {
				return nil, fmt.Errorf("clone VG %s: %w", vgUUID, err)
			}
			finalVGUUID = newUUID
			fmt.Printf("  Clone created: %s\n", finalVGUUID)

			// Get new disk UUIDs from the clone
			fmt.Printf("  Fetching disk UUIDs for clone...\n")
			cloneDisks, err := opts.NutanixClient.ListVolumeDisks(finalVGUUID)
			if err != nil {
				return nil, fmt.Errorf("list disks for clone VG %s: %w", finalVGUUID, err)
			}
			diskUUIDs = joinDiskUUIDs(cloneDisks)
			fmt.Printf("  Clone disk(s): %s\n", diskUUIDs)
		} else {
			fmt.Printf("[dry-run] Would clone VG %s → new VG (disk UUIDs would be fetched after clone)\n", vgUUID)
			finalVGUUID = vgUUID + "-clone-placeholder"
		}

		// --- Unmount source VG if requested ---
		if opts.Unmount && !isImport {
			fmt.Printf("Detaching source VG %s from all VMs...\n", vgUUID)
			if !opts.DryRun {
				if err := detachAllVMs(opts.NutanixClient, vgUUID); err != nil {
					return nil, fmt.Errorf("detach VMs from VG %s: %w", vgUUID, err)
				}
			} else {
				fmt.Printf("[dry-run] Would detach all VMs from source VG %s\n", vgUUID)
			}
		}
	}

	// --- Build new PV ---
	rebuildOpts := transform.RebuildOptions{
		NewPVName:           opts.NewPVName,
		NewVGUUID:           finalVGUUID,
		NewDiskUUIDs:        diskUUIDs,
		ProvisionerIdentity: opts.TargetCSILease,
		PEClusterUUID:       opts.TargetPEClusterUUID,
		PCClusterUUID:       opts.TargetPCClusterUUID,
		TargetMode:          string(opts.TargetMode),
		K8sClusterID:        opts.TargetK8sClusterID,
		CSIVersion:          opts.TargetCSIVersion,
		DeploymentType:      opts.TargetDeploymentType,
	}

	fmt.Printf("Building new PV %q (mode: %s)...\n", opts.NewPVName, opts.TargetMode)
	var newPV *corev1.PersistentVolume
	if isImport {
		fmt.Printf("  Capacity from Nutanix API: %d bytes\n", vg.SizeBytes)
		newPV, err = transform.RebuildFromImport(rebuildOpts, vg.SizeBytes,
			opts.ImportFSType, opts.ImportStorageClass, opts.ImportAccessMode, opts.ImportVolumeMode)
	} else {
		newPV, err = transform.RebuildPV(opts.SourcePV, rebuildOpts)
	}
	if err != nil {
		return nil, fmt.Errorf("build new PV: %w", err)
	}
	fmt.Printf("  VolumeHandle: %s\n", newPV.Spec.CSI.VolumeHandle)

	res := &Result{NewPV: newPV}

	// --- Dry-run: print and exit ---
	if opts.DryRun {
		data, err := yaml.Marshal(newPV)
		if err != nil {
			return nil, err
		}
		fmt.Println("---")
		fmt.Print(string(data))

		// Show what PVC / workloads would be affected
		dryRunPVCName := opts.PVCName
		dryRunPVCNS := opts.PVCNamespace
		if opts.ReplacePVC && dryRunPVCName == "" && opts.SourcePV != nil && opts.SourcePV.Spec.ClaimRef != nil {
			dryRunPVCName = opts.SourcePV.Spec.ClaimRef.Name
			dryRunPVCNS = opts.SourcePV.Spec.ClaimRef.Namespace
			fmt.Printf("[dry-run] Would auto-detect bound PVC from source PV claimRef: %s/%s\n", dryRunPVCNS, dryRunPVCName)
		}
		if dryRunPVCName != "" || opts.PVCManifest != "" {
			fmt.Println("[dry-run] PVC would be created/replaced (not shown)")
		}
		if opts.ReplacePVC && dryRunPVCName != "" {
			pods, _ := k8s.ListPodsUsingPVC(ctx, opts.TargetClient, dryRunPVCNS, dryRunPVCName)
			if len(pods) > 0 {
				fmt.Printf("[dry-run] Would scale down workloads using PVC %s/%s: %s\n",
					dryRunPVCNS, dryRunPVCName, strings.Join(pods, ", "))
			}
		}
		return res, nil
	}

	// --- Confirm ---
	if !opts.Yes {
		pvYAML, _ := yaml.Marshal(newPV)
		fmt.Printf("\nNew PV to be created:\n---\n%s\n", string(pvYAML))
		if !confirm("Apply the above PV? [y/N] ") {
			return nil, fmt.Errorf("aborted by user")
		}
	}

	// --- Apply PV ---
	fmt.Printf("Creating PV %q on target cluster...\n", newPV.Name)
	applied, err := k8s.CreatePV(ctx, opts.TargetClient, newPV)
	if err != nil {
		return nil, err
	}
	res.AppliedPV = applied
	fmt.Printf("  PV %q created successfully.\n", applied.Name)

	// --- PVC binding ---
	// Auto-detect PVC from the source PV's claimRef when --replace-pvc is set
	// and the caller did not explicitly specify --pvc-name.
	if opts.ReplacePVC && opts.PVCName == "" && opts.SourcePV != nil && opts.SourcePV.Spec.ClaimRef != nil {
		opts.PVCName = opts.SourcePV.Spec.ClaimRef.Name
		opts.PVCNamespace = opts.SourcePV.Spec.ClaimRef.Namespace
		fmt.Printf("Auto-detected bound PVC from source PV claimRef: %s/%s\n", opts.PVCNamespace, opts.PVCName)
	}

	if opts.PVCName != "" || opts.PVCManifest != "" {
		pvc, err := bindPVC(ctx, opts, applied)
		if err != nil {
			return nil, err
		}
		res.AppliedPVC = pvc
	}

	// --- Restore scaled-down workloads ---
	if opts.DeferRestore {
		// Caller (batch runner) will aggregate and restore after all PVs are processed.
		res.ScaledWorkloads = opts.ScaledWorkloads
		return res, nil
	}

	RestoreScaledWorkloads(ctx, opts)
	return res, nil
}

// RestoreScaledWorkloads prompts (or auto-restores) any workloads that were scaled
// down during the operation. It is exported so the batch runner can call it once
// after processing all PVs.
func RestoreScaledWorkloads(ctx context.Context, opts *Options) {
	restorables := scaledWorkloadsRestorable(opts.ScaledWorkloads)
	if len(restorables) == 0 {
		return
	}

	fmt.Println()
	fmt.Println("The following workloads were scaled down during this operation:")
	for _, w := range restorables {
		fmt.Printf("  %s/%s (was %d replica(s))\n", w.Kind, w.Name, w.Previous)
	}

	doRestore := opts.RestoreWorkloads
	if !doRestore {
		doRestore = confirm("Scale these workloads back up to their previous replica counts? [y/N] ")
	} else {
		fmt.Println("--restore-workloads set, scaling back up without prompt.")
	}

	if doRestore {
		fmt.Println("Restoring workloads...")
		if err := k8s.ScaleUpWorkloads(ctx, opts.TargetClient, restorables); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not fully restore workloads: %v\n", err)
		} else {
			fmt.Println("Workloads restored.")
		}
	} else {
		fmt.Println("Workloads left scaled down. Scale them up manually when ready.")
	}
}

// scaledWorkloadsRestorable filters out bare pods (Previous == 0 and Kind == "Pod") since
// they cannot be restored by setting a replica count.
func scaledWorkloadsRestorable(all []*k8s.ScaledWorkload) []*k8s.ScaledWorkload {
	var out []*k8s.ScaledWorkload
	for _, w := range all {
		if w.Kind != "Pod" {
			out = append(out, w)
		}
	}
	return out
}

// bindPVC handles PVC creation/binding logic.
func bindPVC(ctx context.Context, opts *Options, pv *corev1.PersistentVolume) (*corev1.PersistentVolumeClaim, error) {
	if opts.PVCManifest != "" {
		return applyPVCManifest(ctx, opts, pv)
	}
	return applyPVCByFlags(ctx, opts, pv)
}

// printPVCYAML prints a PVC manifest to stdout so the user has a record of what was applied.
func printPVCYAML(pvc *corev1.PersistentVolumeClaim) {
	out, err := yaml.Marshal(pvc)
	if err != nil {
		fmt.Printf("Warning: could not marshal PVC to YAML: %v\n", err)
		return
	}
	fmt.Println("---")
	fmt.Print(string(out))
}

// applyPVCManifest reads a PVC YAML file and applies it, patching claimRef on the PV.
func applyPVCManifest(ctx context.Context, opts *Options, pv *corev1.PersistentVolume) (*corev1.PersistentVolumeClaim, error) {
	data, err := os.ReadFile(opts.PVCManifest)
	if err != nil {
		return nil, fmt.Errorf("read PVC manifest %q: %w", opts.PVCManifest, err)
	}
	var pvc corev1.PersistentVolumeClaim
	if err := yaml.Unmarshal(data, &pvc); err != nil {
		return nil, fmt.Errorf("parse PVC manifest: %w", err)
	}
	// Force volumeName to point to our new PV
	pvc.Spec.VolumeName = pv.Name

	existing, err := k8s.GetPVC(ctx, opts.TargetClient, pvc.Namespace, pvc.Name)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		if err := handleExistingPVC(ctx, opts, existing, pv); err != nil {
			return nil, err
		}
	}

	return k8s.CreatePVC(ctx, opts.TargetClient, &pvc)
}

// applyPVCByFlags creates or updates a PVC using the --pvc-name/--pvc-namespace flags.
func applyPVCByFlags(ctx context.Context, opts *Options, pv *corev1.PersistentVolume) (*corev1.PersistentVolumeClaim, error) {
	existing, err := k8s.GetPVC(ctx, opts.TargetClient, opts.PVCNamespace, opts.PVCName)
	if err != nil {
		return nil, err
	}

	if existing != nil {
		if err := handleExistingPVC(ctx, opts, existing, pv); err != nil {
			return nil, err
		}
		// After delete (if --replace-pvc), fall through to create.
		existing, _ = k8s.GetPVC(ctx, opts.TargetClient, opts.PVCNamespace, opts.PVCName)
		if existing != nil {
			// Still exists — unbound/pending case: spec.volumeName is immutable, so we must
			// delete the PVC and recreate it with the new binding.
			fmt.Printf("Recreating PVC %s/%s to bind to PV %q (spec.volumeName is immutable)...\n",
				opts.PVCNamespace, opts.PVCName, pv.Name)
			recreated, err := k8s.RecreatePVCWithVolumeName(ctx, opts.TargetClient, opts.PVCNamespace, opts.PVCName, pv.Name)
			if err != nil {
				return nil, err
			}
			if opts.PVCManifest == "" {
				printPVCYAML(recreated)
			}
			return recreated, nil
		}
	}

	// Create new PVC
	storageClass := pv.Spec.StorageClassName
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      opts.PVCName,
			Namespace: opts.PVCNamespace,
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      pv.Spec.AccessModes,
			StorageClassName: &storageClass,
			VolumeMode:       pv.Spec.VolumeMode,
			VolumeName:       pv.Name,
			Resources: corev1.VolumeResourceRequirements{
				Requests: pv.Spec.Capacity,
			},
		},
	}
	fmt.Printf("Creating PVC %s/%s bound to PV %q...\n", opts.PVCNamespace, opts.PVCName, pv.Name)
	created, err := k8s.CreatePVC(ctx, opts.TargetClient, pvc)
	if err != nil {
		return nil, err
	}
	printPVCYAML(created)
	return created, nil
}

// handleExistingPVC checks the state of an existing PVC and either errors, patches, or deletes it.
func handleExistingPVC(ctx context.Context, opts *Options, existing *corev1.PersistentVolumeClaim, pv *corev1.PersistentVolume) error {
	ns := existing.Namespace
	name := existing.Name

	// Unbound or already bound to our PV: safe to patch
	if existing.Status.Phase == corev1.ClaimPending || existing.Spec.VolumeName == "" {
		return nil
	}
	if existing.Spec.VolumeName == pv.Name {
		return nil
	}

	// Bound to a different PV
	if !opts.ReplacePVC {
		return fmt.Errorf("PVC %s/%s is already bound to PV %q; use --replace-pvc to delete and recreate it",
			ns, name, existing.Spec.VolumeName)
	}

	// Check for active workloads and prompt / honour --allow-pod-disruption
	pods, err := k8s.ListPodsUsingPVC(ctx, opts.TargetClient, ns, name)
	if err != nil {
		fmt.Fprintf(os.Stderr, "  Warning: could not check pod usage: %v\n", err)
	} else if len(pods) > 0 {
		fmt.Printf("Active workloads using PVC %s/%s: %s\n", ns, name, strings.Join(pods, ", "))
		if !opts.AllowPodDisruption {
			if !confirm("Scale down these workloads to 0 replicas? [y/N] ") {
				return fmt.Errorf("aborted: stop workloads manually or re-run with --allow-pod-disruption")
			}
		} else {
			fmt.Printf("  --allow-pod-disruption set, scaling down without prompt.\n")
		}
		fmt.Printf("Scaling down workloads using PVC %s/%s...\n", ns, name)
		sw, err := k8s.ScaleDownWorkloadsForPVC(ctx, opts.TargetClient, ns, name)
		if err != nil {
			return fmt.Errorf("scale down workloads: %w", err)
		}
		opts.ScaledWorkloads = append(opts.ScaledWorkloads, sw...)
	}

	if !opts.Yes {
		if !confirm(fmt.Sprintf("Delete PVC %s/%s (bound to %q) and recreate? [y/N] ", ns, name, existing.Spec.VolumeName)) {
			return fmt.Errorf("aborted by user")
		}
	}
	fmt.Printf("Deleting PVC %s/%s...\n", ns, name)
	return k8s.DeletePVC(ctx, opts.TargetClient, ns, name)
}

// detachAllVMs detaches all VMs from a VG.
func detachAllVMs(client ntnx.Client, vgUUID string) error {
	attachments, err := client.ListVMAttachments(vgUUID)
	if err != nil {
		return err
	}
	if len(attachments) == 0 {
		fmt.Printf("  No VMs attached to VG %s — nothing to detach.\n", vgUUID)
		return nil
	}
	fmt.Printf("  Found %d VM attachment(s).\n", len(attachments))
	for _, a := range attachments {
		fmt.Printf("  Detaching VM %s from VG %s...\n", a.VMUUID, vgUUID)
		if err := client.DetachVM(vgUUID, a.VMUUID); err != nil {
			return err
		}
		fmt.Printf("  VM %s detached.\n", a.VMUUID)
	}
	return nil
}

// joinDiskUUIDs returns a comma-separated list of disk UUIDs.
func joinDiskUUIDs(disks []ntnx.VolumeDisk) string {
	ids := make([]string, 0, len(disks))
	for _, d := range disks {
		ids = append(ids, d.UUID)
	}
	return strings.Join(ids, ",")
}

// confirm prompts for a y/n answer and returns true for "y"/"yes".
func confirm(prompt string) bool {
	fmt.Print(prompt)
	scanner := bufio.NewScanner(os.Stdin)
	if scanner.Scan() {
		answer := strings.TrimSpace(strings.ToLower(scanner.Text()))
		return answer == "y" || answer == "yes"
	}
	return false
}
