package cmd

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	"k8s.io/client-go/kubernetes"

	k8sclient "github.com/yehlo/nx-pvctl/internal/k8s"
	"github.com/yehlo/nx-pvctl/internal/nutanix"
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
created first, leaving the original fully intact.

Selectors: exactly one of --pv, --statefulset, --deployment, or
(--namespace + --all) must be specified.`,
	Example: `  # Convert a single PV
  nx-pvctl convert --context mycluster --pv pvc-abc123

  # Convert all PVs for a StatefulSet (namespace defaults to kubeconfig context namespace)
  nx-pvctl convert --context mycluster --statefulset prometheus --namespace monitoring

  # Convert all PVs for a Deployment
  nx-pvctl convert --context mycluster --deployment my-app

  # Convert every Nutanix CSI PV in a namespace
  nx-pvctl convert --context mycluster --namespace monitoring --all

  # Preview without applying
  nx-pvctl convert --context mycluster --pv pvc-abc123 --dry-run`,
	RunE: runConvert,
}

var (
	convertContext            string
	convertPV                 string
	convertClone              bool
	convertUnmount            bool
	convertPVName             string
	convertPVCName            string
	convertPVCNamespace       string
	convertPVCManifest        string
	convertReplacePVC         bool
	convertDryRun             bool
	convertYes                bool
	convertAllowPodDisruption bool
	convertRestoreWorkloads   bool
	// batch selector flags
	convertStatefulSet     string
	convertDeployment      string
	convertNamespace       string
	convertAll             bool
	convertContinueOnError bool
)

func init() {
	f := convertCmd.Flags()
	// single-PV flags
	f.StringVar(&convertContext, "context", "", "Kubeconfig context for the cluster (defaults to current context)")
	f.StringVar(&convertPV, "pv", "", "Name of the PersistentVolume to convert")
	f.BoolVar(&convertClone, "clone", false, "Clone the VolumeGroup before creating the new PV")
	f.BoolVar(&convertUnmount, "unmount", false, "Detach the source VG from all VMs after cloning (requires --clone)")
	f.StringVar(&convertPVName, "pv-name", "", "Name for the new PV (single-PV mode only; default: <pv>-converted)")
	f.StringVar(&convertPVCName, "pvc-name", "", "Bind new PV to a PVC with this name (single-PV mode only)")
	f.StringVar(&convertPVCNamespace, "pvc-namespace", "", "Namespace of the PVC (single-PV mode only)")
	f.StringVar(&convertPVCManifest, "pvc-manifest", "", "Path to a PVC YAML manifest (single-PV mode only)")
	f.BoolVar(&convertReplacePVC, "replace-pvc", false, "Delete and recreate the PVC if already bound (auto-detects PVC from source PV claimRef if --pvc-name is not set)")
	f.BoolVar(&convertDryRun, "dry-run", false, "Preview the new PV manifest without applying anything")
	f.BoolVarP(&convertYes, "yes", "y", false, "Skip confirmation prompts")
	f.BoolVar(&convertAllowPodDisruption, "allow-pod-disruption", false, "Skip confirmation before scaling down workloads that use the PVC being replaced")
	f.BoolVar(&convertRestoreWorkloads, "restore-workloads", false, "Automatically scale workloads back up to their previous replica counts after the operation completes")
	// batch selector flags
	f.StringVar(&convertStatefulSet, "statefulset", "", "Convert all PVs belonging to this StatefulSet")
	f.StringVar(&convertDeployment, "deployment", "", "Convert all PVs belonging to this Deployment")
	f.StringVar(&convertNamespace, "namespace", "", "Namespace scope (defaults to kubeconfig context namespace when not set)")
	f.BoolVar(&convertAll, "all", false, "Convert every Nutanix CSI PV in --namespace (requires --namespace, incompatible with --statefulset/--deployment)")
	f.BoolVar(&convertContinueOnError, "continue-on-error", false, "In batch mode: log failures and continue instead of stopping on first error")
}

func runConvert(cmd *cobra.Command, args []string) error {
	ctx := context.Background()

	// --- Flag validation ---
	isBatch := convertStatefulSet != "" || convertDeployment != "" || convertAll

	if convertPV != "" && isBatch {
		return fmt.Errorf("--pv is mutually exclusive with batch selectors (--statefulset, --deployment, --all)")
	}
	if convertPV == "" && !isBatch {
		return fmt.Errorf("specify one of --pv, --statefulset, --deployment, or (--namespace + --all)")
	}
	if convertAll && (convertStatefulSet != "" || convertDeployment != "") {
		return fmt.Errorf("--all is incompatible with --statefulset and --deployment")
	}
	if convertUnmount && !convertClone {
		return fmt.Errorf("--unmount requires --clone")
	}
	if convertPVCManifest != "" && convertPVCName != "" {
		return fmt.Errorf("--pvc-manifest and --pvc-name are mutually exclusive")
	}
	if isBatch && (convertPVCName != "" || convertPVCManifest != "" || convertPVName != "") {
		return fmt.Errorf("--pvc-name, --pvc-manifest, and --pv-name are not available in batch mode")
	}

	// --- Kubernetes client ---
	kclient, err := k8sclient.NewClient(kubeconfig, convertContext)
	if err != nil {
		return fmt.Errorf("kubeconfig (%s): %w", contextDisplay(convertContext), err)
	}

	if !isBatch {
		return runConvertSingle(ctx, kclient)
	}

	// --- Batch mode: resolve namespace ---
	if convertNamespace == "" {
		convertNamespace, err = k8sclient.CurrentNamespace(kubeconfig, convertContext)
		if err != nil {
			return fmt.Errorf("resolve default namespace: %w", err)
		}
		fmt.Printf("--namespace not set, using context namespace: %q\n", convertNamespace)
	}

	// --- Resolve PVCPVPairs ---
	var pairs []*k8sclient.PVCPVPair
	switch {
	case convertStatefulSet != "":
		fmt.Printf("Resolving PVs for StatefulSet %q/%q...\n", convertNamespace, convertStatefulSet)
		pairs, err = k8sclient.ResolvePVsForStatefulSet(ctx, kclient, convertNamespace, convertStatefulSet, driverName)
	case convertDeployment != "":
		fmt.Printf("Resolving PVs for Deployment %q/%q...\n", convertNamespace, convertDeployment)
		pairs, err = k8sclient.ResolvePVsForDeployment(ctx, kclient, convertNamespace, convertDeployment, driverName)
	default: // --all
		fmt.Printf("Resolving all %q PVs in namespace %q...\n", driverName, convertNamespace)
		pairs, err = k8sclient.ResolvePVsForNamespace(ctx, kclient, convertNamespace, driverName)
	}
	if err != nil {
		return err
	}
	fmt.Printf("  Found %d PV(s) to convert.\n", len(pairs))

	// --- Detect target cluster mode once ---
	tgtMode, err := k8sclient.GetMode(ctx, kclient)
	if err != nil {
		return err
	}

	// --- Base opts shared across all iterations ---
	baseOpts := &workflow.Options{
		SourceClient:       kclient,
		TargetClient:       kclient,
		TargetMode:         tgtMode,
		Clone:              convertClone,
		Unmount:            convertUnmount,
		DryRun:             convertDryRun,
		Yes:                convertYes,
		ReplacePVC:         true, // always replace PVCs in batch (PVCs must be rebound to new PVs)
		AllowPodDisruption: convertAllowPodDisruption,
		RestoreWorkloads:   convertRestoreWorkloads,
		DriverName:         driverName,
		DeferRestore:       true,
	}

	if err := populateTargetClusterInfo(ctx, baseOpts, kclient); err != nil {
		return err
	}

	return runConvertBatch(ctx, kclient, pairs, baseOpts, tgtMode)
}

// runConvertSingle handles the existing single-PV convert path.
func runConvertSingle(ctx context.Context, kclient kubernetes.Interface) error {
	pvName := convertPVName
	if pvName == "" {
		pvName = convertPV + "-converted"
	}

	fmt.Printf("Reading PV %q from %q...\n", convertPV, contextDisplay(convertContext))
	sourcePV, err := k8sclient.GetPV(ctx, kclient, convertPV)
	if err != nil {
		return err
	}

	if sourcePV.Spec.CSI != nil {
		if handle, err2 := transform.ParseVolumeHandle(sourcePV.Spec.CSI.VolumeHandle); err2 == nil {
			fmt.Printf("  VolumeGroup UUID: %s\n", handle.VolumeGroupUUID)
		}
	}

	var srcMode k8sclient.CSIMode
	if transform.IsPEModePV(sourcePV) {
		srcMode = k8sclient.CSIModePE
	} else {
		srcMode = k8sclient.CSIModePC
	}

	tgtMode, err := k8sclient.GetMode(ctx, kclient)
	if err != nil {
		return err
	}
	fmt.Printf("  Source PV mode: %s → Target cluster mode: %s\n", srcMode, tgtMode)

	if srcMode == tgtMode && !convertClone {
		fmt.Printf("  PV %q is already in %s mode — nothing to do.\n", convertPV, tgtMode)
		return nil
	}

	peUUID := transform.ExtractPEClusterUUIDFromPV(sourcePV)
	if peUUID != "" {
		fmt.Printf("  PE cluster UUID (from source PV): %s\n", peUUID)
	}

	fmt.Printf("Connecting to Nutanix...\n")
	ntnxClient, _, err := resolveNutanixClient(ctx, kclient, peUUID, peCredentialSecret, peCredentialSecretNS)
	if err != nil {
		return err
	}

	opts := &workflow.Options{
		SourceClient:       kclient,
		TargetClient:       kclient,
		NutanixClient:      ntnxClient,
		SourcePV:           sourcePV,
		NewPVName:          pvName,
		TargetMode:         tgtMode,
		Clone:              convertClone,
		Unmount:            convertUnmount,
		DryRun:             convertDryRun,
		Yes:                convertYes,
		PVCName:            convertPVCName,
		PVCNamespace:       convertPVCNamespace,
		PVCManifest:        convertPVCManifest,
		ReplacePVC:         convertReplacePVC,
		AllowPodDisruption: convertAllowPodDisruption,
		RestoreWorkloads:   convertRestoreWorkloads,
		DriverName:         driverName,
	}

	if err := resolvePEAndPCUUIDs(opts, sourcePV, srcMode, tgtMode, ntnxClient); err != nil {
		return err
	}

	if err := populateTargetClusterInfo(ctx, opts, kclient); err != nil {
		return err
	}

	_, err = workflow.Run(ctx, opts)
	return err
}

// runConvertBatch converts all pairs, deferring the workload restore until after
// the last PV so the user is prompted only once.
func runConvertBatch(ctx context.Context, kclient kubernetes.Interface, pairs []*k8sclient.PVCPVPair, baseOpts *workflow.Options, tgtMode k8sclient.CSIMode) error {
	// Cache resolved Nutanix clients by PE UUID to avoid redundant credential probing.
	ntnxCache := map[string]nutanix.Client{}

	var allScaled []*k8sclient.ScaledWorkload
	var errMsgs []string
	var skipCount int

	for i, pair := range pairs {
		pvName := pair.PV.Name
		fmt.Printf("\n[%d/%d] Converting PV %q (PVC %s/%s)...\n",
			i+1, len(pairs), pvName, pair.PVC.Namespace, pair.PVC.Name)

		// Determine source mode from this PV.
		srcMode := k8sclient.CSIModePC
		if transform.IsPEModePV(pair.PV) {
			srcMode = k8sclient.CSIModePE
		}

		// Skip if the PV is already in the target mode (and we are not cloning).
		if srcMode == tgtMode && !baseOpts.Clone {
			fmt.Printf("  Already in %s mode — skipping.\n", tgtMode)
			skipCount++
			continue
		}

		// Resolve (or reuse cached) Nutanix client for this PV's PE cluster.
		peUUID := transform.ExtractPEClusterUUIDFromPV(pair.PV)
		ntnxCl, ok := ntnxCache[peUUID]
		if !ok {
			var err error
			fmt.Printf("  Connecting to Nutanix (PE %s)...\n", peUUID)
			ntnxCl, _, err = resolveNutanixClient(ctx, kclient, peUUID, peCredentialSecret, peCredentialSecretNS)
			if err != nil {
				msg := fmt.Sprintf("PV %q: connect to Nutanix: %v", pvName, err)
				if !convertContinueOnError {
					return fmt.Errorf("%s", msg)
				}
				fmt.Printf("  Error: %s\n", msg)
				errMsgs = append(errMsgs, msg)
				continue
			}
			ntnxCache[peUUID] = ntnxCl
		}

		// Build per-PV opts from a shallow copy of baseOpts.
		iterOpts := *baseOpts
		iterOpts.SourcePV = pair.PV
		iterOpts.NutanixClient = ntnxCl
		iterOpts.PVCName = pair.PVC.Name
		iterOpts.PVCNamespace = pair.PVC.Namespace
		iterOpts.NewPVName = pvName + "-converted"
		iterOpts.ScaledWorkloads = nil // reset per iteration; aggregated via result below

		if err := resolvePEAndPCUUIDs(&iterOpts, pair.PV, srcMode, tgtMode, ntnxCl); err != nil {
			msg := fmt.Sprintf("PV %q: resolve cluster UUIDs: %v", pvName, err)
			if !convertContinueOnError {
				return fmt.Errorf("%s", msg)
			}
			fmt.Printf("  Error: %s\n", msg)
			errMsgs = append(errMsgs, msg)
			continue
		}

		result, err := workflow.Run(ctx, &iterOpts)
		if result != nil {
			allScaled = append(allScaled, result.ScaledWorkloads...)
		}
		if err != nil {
			msg := fmt.Sprintf("PV %q: %v", pvName, err)
			if !convertContinueOnError {
				return fmt.Errorf("%s", msg)
			}
			fmt.Printf("  Error: %s\n", msg)
			errMsgs = append(errMsgs, msg)
		}
	}

	// --- Single restore prompt for the whole batch (skipped in dry-run) ---
	if !baseOpts.DryRun {
		restoreOpts := *baseOpts
		restoreOpts.ScaledWorkloads = allScaled
		restoreOpts.DeferRestore = false
		workflow.RestoreScaledWorkloads(ctx, &restoreOpts)
	}

	// --- Summary ---
	prefix := ""
	if baseOpts.DryRun {
		prefix = "[dry-run] "
	}
	processed := len(pairs) - skipCount - len(errMsgs)
	fmt.Printf("\n%sBatch complete: %d converted, %d skipped (already correct mode), %d error(s)",
		prefix, processed, skipCount, len(errMsgs))
	if len(errMsgs) > 0 {
		fmt.Println(":")
		for _, m := range errMsgs {
			fmt.Printf("  - %s\n", m)
		}
		return fmt.Errorf("%d PV(s) failed during batch conversion", len(errMsgs))
	}
	fmt.Println(".")
	return nil
}
