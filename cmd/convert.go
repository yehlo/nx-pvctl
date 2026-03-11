package cmd

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	k8sclient "github.com/yehlo/nx-pvctl/internal/k8s"
	"github.com/yehlo/nx-pvctl/internal/transform"
	"github.com/yehlo/nx-pvctl/internal/workflow"
)

var convertCmd = &cobra.Command{
	Use:   "convert",
	Short: "Convert a PV between PC and PE CSI modes on the same cluster",
	Long: `convert reconstructs a PersistentVolume on the same cluster in the opposite
CSI mode. The target mode is detected automatically from the cluster's
ntnx-init-configmap (i.e. the CSI must already have been switched before running
this command).

Without --clone, the new PV references the same Nutanix VolumeGroup and the
source PV is patched to reclaimPolicy=Retain. With --clone, a VG clone is
created first, leaving the original fully intact.`,
	Example: `  # Convert a PC-mode PV to PE mode (CSI already switched)
  nx-pvctl convert --context mycluster --pv pvc-abc123

  # Convert with a clone (keep original data intact)
  nx-pvctl convert --context mycluster --pv pvc-abc123 --clone --unmount

  # Preview the new PV without applying
  nx-pvctl convert --context mycluster --pv pvc-abc123 --dry-run`,
	RunE: runConvert,
}

var (
	convertContext      string
	convertPV           string
	convertClone        bool
	convertUnmount      bool
	convertPVName       string
	convertPVCName      string
	convertPVCNamespace string
	convertPVCManifest  string
	convertReplacePVC   bool
	convertDryRun       bool
	convertYes          bool
)

func init() {
	f := convertCmd.Flags()
	f.StringVar(&convertContext, "context", "", "Kubeconfig context for the cluster (defaults to current context)")
	f.StringVar(&convertPV, "pv", "", "Name of the PersistentVolume to convert (required)")
	f.BoolVar(&convertClone, "clone", false, "Clone the VolumeGroup before creating the new PV")
	f.BoolVar(&convertUnmount, "unmount", false, "Detach the source VG from all VMs after cloning (requires --clone)")
	f.StringVar(&convertPVName, "pv-name", "", "Name for the new PV (default: <pv>-converted)")
	f.StringVar(&convertPVCName, "pvc-name", "", "Bind new PV to a PVC with this name")
	f.StringVar(&convertPVCNamespace, "pvc-namespace", "", "Namespace of the PVC")
	f.StringVar(&convertPVCManifest, "pvc-manifest", "", "Path to a PVC YAML manifest to apply")
	f.BoolVar(&convertReplacePVC, "replace-pvc", false, "Delete and recreate the PVC if already bound (auto-detects PVC from source PV claimRef if --pvc-name is not set)")
	f.BoolVar(&convertDryRun, "dry-run", false, "Preview the new PV manifest without applying anything")
	f.BoolVarP(&convertYes, "yes", "y", false, "Skip confirmation prompts")

	_ = convertCmd.MarkFlagRequired("pv")
}

func runConvert(cmd *cobra.Command, args []string) error {
	ctx := context.Background()

	if convertUnmount && !convertClone {
		return fmt.Errorf("--unmount requires --clone")
	}
	if convertPVCManifest != "" && convertPVCName != "" {
		return fmt.Errorf("--pvc-manifest and --pvc-name are mutually exclusive")
	}

	pvName := convertPVName
	if pvName == "" {
		pvName = convertPV + "-converted"
	}

	kclient, err := k8sclient.NewClient(kubeconfig, convertContext)
	if err != nil {
		return fmt.Errorf("kubeconfig (%s): %w", contextDisplay(convertContext), err)
	}

	// Read source PV
	fmt.Printf("Reading PV %q from %q...\n", convertPV, contextDisplay(convertContext))
	sourcePV, err := k8sclient.GetPV(ctx, kclient, convertPV)
	if err != nil {
		return err
	}

	// Log VG UUID from the source PV
	if sourcePV.Spec.CSI != nil {
		if handle, err2 := transform.ParseVolumeHandle(sourcePV.Spec.CSI.VolumeHandle); err2 == nil {
			fmt.Printf("  VolumeGroup UUID: %s\n", handle.VolumeGroupUUID)
		}
	}

	// Determine source mode from PV attributes
	var srcMode k8sclient.CSIMode
	if transform.IsPEModePV(sourcePV) {
		srcMode = k8sclient.CSIModePE
	} else {
		srcMode = k8sclient.CSIModePC
	}

	// Detect target mode from cluster config
	tgtMode, err := k8sclient.GetMode(ctx, kclient)
	if err != nil {
		return err
	}
	fmt.Printf("  Source PV mode: %s → Target cluster mode: %s\n", srcMode, tgtMode)

	if srcMode == tgtMode {
		fmt.Printf("  Note: source PV and target cluster are both in %s mode — PV will be reconstructed for the same mode.\n", tgtMode)
	}

	// Extract PE UUID early — needed to select the right pe-secret-N.
	peUUID := transform.ExtractPEClusterUUIDFromPV(sourcePV)
	if peUUID != "" {
		fmt.Printf("  PE cluster UUID (from source PV): %s\n", peUUID)
	}

	// Build Nutanix client
	fmt.Printf("Connecting to Nutanix...\n")
	ntnxClient, _, err := resolveNutanixClient(ctx, kclient, peUUID, peCredentialSecret, peCredentialSecretNS)
	if err != nil {
		return err
	}

	opts := &workflow.Options{
		SourceClient:  kclient,
		TargetClient:  kclient, // same cluster
		NutanixClient: ntnxClient,
		SourcePV:      sourcePV,
		NewPVName:     pvName,
		TargetMode:    tgtMode,
		Clone:         convertClone,
		Unmount:       convertUnmount,
		DryRun:        convertDryRun,
		Yes:           convertYes,
		PVCName:       convertPVCName,
		PVCNamespace:  convertPVCNamespace,
		PVCManifest:   convertPVCManifest,
		ReplacePVC:         convertReplacePVC,
		AllowPodDisruption: allowPodDisruption,
		RestoreWorkloads:   restoreWorkloads,
	}

	if err := resolvePEAndPCUUIDs(ctx, opts, sourcePV, srcMode, tgtMode, kclient, ntnxClient, ntnxClient); err != nil {
		return err
	}

	if err := populateTargetClusterInfo(ctx, opts, kclient); err != nil {
		return err
	}

	_, err = workflow.Run(ctx, opts)
	return err
}
