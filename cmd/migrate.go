package cmd

import (
	"context"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	k8sclient "github.com/yehlo/nx-pvctl/internal/k8s"
	"github.com/yehlo/nx-pvctl/internal/transform"
	"github.com/yehlo/nx-pvctl/internal/workflow"
)

var migrateCmd = &cobra.Command{
	Use:   "migrate",
	Short: "Migrate a PV from a source to a target Kubernetes cluster",
	Long: `migrate reads an existing PersistentVolume from a source cluster and
reconstructs it on a target cluster. It automatically handles mode conversion
if the source and target clusters run different CSI modes (PC↔PE).

Without --clone, the new PV references the same Nutanix VolumeGroup and the
source PV is patched to reclaimPolicy=Retain as a safety guard. With --clone,
a thin VolumeGroup clone is created first and the source is left untouched.`,
	Example: `  # Migrate a PV to another cluster (no data copy)
  nx-pvctl migrate --source-context prod --source-pv pvc-abc123 \
    --target-context staging

  # Migrate with VG clone (independent storage copy)
  nx-pvctl migrate --source-context prod --source-pv pvc-abc123 \
    --target-context staging --clone --unmount

  # Dry-run: preview the new PV manifest
  nx-pvctl migrate --source-context prod --source-pv pvc-abc123 \
    --target-context staging --dry-run`,
	RunE: runMigrate,
}

var (
	migrateSourceContext string
	migrateSourcePV      string
	migrateTargetContext string
	migrateClone         bool
	migrateUnmount       bool
	migratePVName        string
	migratePVCName       string
	migratePVCNamespace  string
	migratePVCManifest   string
	migrateReplacePVC    bool
	migrateDryRun        bool
	migrateYes           bool
)

func init() {
	f := migrateCmd.Flags()
	f.StringVar(&migrateSourceContext, "source-context", "", "Kubeconfig context for the source cluster (defaults to current context)")
	f.StringVar(&migrateSourcePV, "source-pv", "", "Name of the source PersistentVolume (required)")
	f.StringVar(&migrateTargetContext, "target-context", "", "Kubeconfig context for the target cluster (defaults to current context)")
	f.BoolVar(&migrateClone, "clone", false, "Clone the VolumeGroup before creating the new PV")
	f.BoolVar(&migrateUnmount, "unmount", false, "Detach the source VG from all VMs after cloning (requires --clone)")
	f.StringVar(&migratePVName, "pv-name", "", "Name for the new PV (default: <source-pv>-migrated)")
	f.StringVar(&migratePVCName, "pvc-name", "", "Bind new PV to a PVC with this name")
	f.StringVar(&migratePVCNamespace, "pvc-namespace", "", "Namespace of the target PVC")
	f.StringVar(&migratePVCManifest, "pvc-manifest", "", "Path to a PVC YAML manifest to apply")
	f.BoolVar(&migrateReplacePVC, "replace-pvc", false, "Delete and recreate the PVC if already bound (auto-detects PVC from source PV claimRef if --pvc-name is not set)")
	f.BoolVar(&migrateDryRun, "dry-run", false, "Preview the new PV manifest without applying anything")
	f.BoolVarP(&migrateYes, "yes", "y", false, "Skip confirmation prompts")

	_ = migrateCmd.MarkFlagRequired("source-pv")
}

func runMigrate(cmd *cobra.Command, args []string) error {
	ctx := context.Background()

	if migrateUnmount && !migrateClone {
		return fmt.Errorf("--unmount requires --clone")
	}
	if migratePVCManifest != "" && migratePVCName != "" {
		return fmt.Errorf("--pvc-manifest and --pvc-name are mutually exclusive")
	}

	pvName := migratePVName
	if pvName == "" {
		pvName = migrateSourcePV + "-migrated"
	}

	// Build k8s clients
	srcClient, err := k8sclient.NewClient(kubeconfig, migrateSourceContext)
	if err != nil {
		return fmt.Errorf("source kubeconfig (%s): %w", contextDisplay(migrateSourceContext), err)
	}
	tgtClient, err := k8sclient.NewClient(kubeconfig, migrateTargetContext)
	if err != nil {
		return fmt.Errorf("target kubeconfig (%s): %w", contextDisplay(migrateTargetContext), err)
	}

	// Read source PV — must happen before Nutanix client resolution so we can
	// extract the PE UUID for multi-PE credential probing.
	fmt.Printf("Reading source PV %q from %q...\n", migrateSourcePV, contextDisplay(migrateSourceContext))
	sourcePV, err := k8sclient.GetPV(ctx, srcClient, migrateSourcePV)
	if err != nil {
		return err
	}

	// Extract PE UUID early — needed to select the right pe-secret-N.
	peUUID := transform.ExtractPEClusterUUIDFromPV(sourcePV)
	if peUUID != "" {
		fmt.Printf("  PE cluster UUID (from source PV): %s\n", peUUID)
	}

	// Log VG UUID extracted from volumeHandle
	if sourcePV.Spec.CSI != nil {
		if handle, err2 := transform.ParseVolumeHandle(sourcePV.Spec.CSI.VolumeHandle); err2 == nil {
			fmt.Printf("  VolumeGroup UUID: %s\n", handle.VolumeGroupUUID)
		}
	}

	// Build Nutanix client from source cluster (VG lives there).
	fmt.Printf("Connecting to Nutanix (source cluster)...\n")
	srcNtnx, srcMode, err := resolveNutanixClient(ctx, srcClient, peUUID, peCredentialSecret, peCredentialSecretNS)
	if err != nil {
		return err
	}

	// Detect target mode
	fmt.Printf("Detecting target cluster CSI mode...\n")
	tgtMode, err := k8sclient.GetMode(ctx, tgtClient)
	if err != nil {
		return err
	}
	fmt.Printf("  Source CSI mode: %s → Target CSI mode: %s\n", srcMode, tgtMode)

	// Build target Nutanix client (needed for PC UUID lookup if target is PC mode).
	// The PE UUID is the same — both clusters share the same Nutanix backend.
	fmt.Printf("Connecting to Nutanix (target cluster)...\n")
	tgtNtnxClient, _, err := resolveNutanixClient(ctx, tgtClient, peUUID, peCredentialSecret, peCredentialSecretNS)
	if err != nil {
		fmt.Fprintf(os.Stderr, "  Warning: could not connect to target Nutanix: %v\n", err)
		tgtNtnxClient = nil
	}

	opts := &workflow.Options{
		SourceClient:  srcClient,
		TargetClient:  tgtClient,
		NutanixClient: srcNtnx,
		SourcePV:      sourcePV,
		NewPVName:     pvName,
		TargetMode:    tgtMode,
		Clone:         migrateClone,
		Unmount:       migrateUnmount,
		DryRun:        migrateDryRun,
		Yes:           migrateYes,
		PVCName:       migratePVCName,
		PVCNamespace:  migratePVCNamespace,
		PVCManifest:   migratePVCManifest,
		ReplacePVC:         migrateReplacePVC,
		AllowPodDisruption: allowPodDisruption,
		RestoreWorkloads:   restoreWorkloads,
	}

	if err := resolvePEAndPCUUIDs(ctx, opts, sourcePV, srcMode, tgtMode, tgtClient, srcNtnx, tgtNtnxClient); err != nil {
		return err
	}

	if err := populateTargetClusterInfo(ctx, opts, tgtClient); err != nil {
		return err
	}

	_, err = workflow.Run(ctx, opts)
	return err
}
