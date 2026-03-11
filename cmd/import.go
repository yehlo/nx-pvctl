package cmd

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	k8sclient "github.com/yehlo/nx-pvctl/internal/k8s"
	"github.com/yehlo/nx-pvctl/internal/workflow"
)

var importCmd = &cobra.Command{
	Use:   "import",
	Short: "Import an existing Nutanix VolumeGroup as a Kubernetes PersistentVolume",
	Long: `import creates a PersistentVolume for a Nutanix VolumeGroup that is not
currently managed by any Kubernetes cluster. The VolumeGroup UUID and PE cluster
UUID must be provided. The volume capacity is fetched from the Nutanix API.

This is useful for importing volumes from deleted clusters, manually created VGs,
or disaster-recovery scenarios.`,
	Example: `  # Import a VG into a PE-mode cluster
  nx-pvctl import --context mycluster \
    --vg-uuid 910f585a-43a9-4269-481a-ac818a41e295 \
    --pe-cluster-uuid 0006384e-e512-f373-5e8e-7cc2558da53c \
    --pv-name my-imported-pv

  # Import and bind to an existing PVC
  nx-pvctl import --context mycluster \
    --vg-uuid 910f585a-43a9-4269-481a-ac818a41e295 \
    --pe-cluster-uuid 0006384e-e512-f373-5e8e-7cc2558da53c \
    --pv-name my-imported-pv \
    --pvc-name my-pvc --pvc-namespace default

  # Dry-run: see what PV would be created
  nx-pvctl import --context mycluster \
    --vg-uuid 910f585a-43a9-4269-481a-ac818a41e295 \
    --pe-cluster-uuid 0006384e-e512-f373-5e8e-7cc2558da53c \
    --dry-run`,
	RunE: runImport,
}

var (
	importContext       string
	importVGUUID        string
	importPEClusterUUID string
	importPVName        string
	importStorageClass  string
	importAccessMode    string
	importVolumeMode    string
	importFSType        string
	importPVCName       string
	importPVCNamespace  string
	importPVCManifest   string
	importReplacePVC    bool
	importDryRun        bool
	importYes           bool
)

func init() {
	f := importCmd.Flags()
	f.StringVar(&importContext, "context", "", "Kubeconfig context for the target cluster (defaults to current context)")
	f.StringVar(&importVGUUID, "vg-uuid", "", "UUID of the Nutanix VolumeGroup to import (required)")
	f.StringVar(&importPEClusterUUID, "pe-cluster-uuid", "", "UUID of the Prism Element cluster hosting the VG (required)")
	f.StringVar(&importPVName, "pv-name", "", "Name for the new PersistentVolume (required)")
	f.StringVar(&importStorageClass, "storage-class", "block", "StorageClass name for the new PV")
	f.StringVar(&importAccessMode, "access-mode", "ReadWriteOnce", "Access mode: ReadWriteOnce, ReadWriteMany, ReadOnlyMany")
	f.StringVar(&importVolumeMode, "volume-mode", "Filesystem", "Volume mode: Filesystem or Block")
	f.StringVar(&importFSType, "fs-type", "ext4", "Filesystem type (ext4, xfs, etc.)")
	f.StringVar(&importPVCName, "pvc-name", "", "Bind new PV to a PVC with this name")
	f.StringVar(&importPVCNamespace, "pvc-namespace", "", "Namespace of the PVC")
	f.StringVar(&importPVCManifest, "pvc-manifest", "", "Path to a PVC YAML manifest to apply")
	f.BoolVar(&importReplacePVC, "replace-pvc", false, "Delete and recreate the PVC if already bound")
	f.BoolVar(&importDryRun, "dry-run", false, "Preview the new PV manifest without applying anything")
	f.BoolVarP(&importYes, "yes", "y", false, "Skip confirmation prompts")

	_ = importCmd.MarkFlagRequired("vg-uuid")
	_ = importCmd.MarkFlagRequired("pe-cluster-uuid")
	_ = importCmd.MarkFlagRequired("pv-name")
}

func runImport(cmd *cobra.Command, args []string) error {
	ctx := context.Background()

	if importPVCManifest != "" && importPVCName != "" {
		return fmt.Errorf("--pvc-manifest and --pvc-name are mutually exclusive")
	}

	kclient, err := k8sclient.NewClient(kubeconfig, importContext)
	if err != nil {
		return fmt.Errorf("kubeconfig (%s): %w", contextDisplay(importContext), err)
	}

	fmt.Printf("Importing VolumeGroup %s on PE cluster %s...\n", importVGUUID, importPEClusterUUID)

	// Detect target cluster mode
	tgtMode, err := k8sclient.GetMode(ctx, kclient)
	if err != nil {
		return err
	}
	fmt.Printf("Target cluster CSI mode: %s\n", tgtMode)

	// Build Nutanix client — use --pe-cluster-uuid as the PE UUID for credential probing.
	fmt.Printf("Connecting to Nutanix...\n")
	ntnxClient, _, err := resolveNutanixClient(ctx, kclient, importPEClusterUUID, peCredentialSecret, peCredentialSecretNS)
	if err != nil {
		return err
	}

	opts := &workflow.Options{
		SourceClient:        kclient,
		TargetClient:        kclient,
		NutanixClient:       ntnxClient,
		SourcePV:            nil, // import mode: no source PV
		ImportVGUUID:        importVGUUID,
		ImportPEClusterUUID: importPEClusterUUID,
		ImportStorageClass:  importStorageClass,
		ImportAccessMode:    importAccessMode,
		ImportVolumeMode:    importVolumeMode,
		ImportFSType:        importFSType,
		NewPVName:           importPVName,
		TargetMode:          tgtMode,
		TargetPEClusterUUID: importPEClusterUUID,
		DryRun:              importDryRun,
		Yes:                 importYes,
		PVCName:             importPVCName,
		PVCNamespace:        importPVCNamespace,
		PVCManifest:         importPVCManifest,
		ReplacePVC:          importReplacePVC,
		AllowPodDisruption:  allowPodDisruption,
	}

	// For PC mode target, we also need the PC cluster UUID
	if tgtMode == k8sclient.CSIModePC {
		cl, err := ntnxClient.GetCluster()
		if err != nil {
			return fmt.Errorf("get PC cluster UUID: %w", err)
		}
		opts.TargetPCClusterUUID = cl.UUID
		fmt.Printf("  PC cluster UUID: %s\n", cl.UUID)
	}

	if err := populateTargetClusterInfo(ctx, opts, kclient); err != nil {
		return err
	}

	_, err = workflow.Run(ctx, opts)
	return err
}
