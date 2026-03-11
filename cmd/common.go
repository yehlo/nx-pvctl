package cmd

import (
	"context"
	"fmt"
	"os"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"

	k8sclient "github.com/yehlo/nx-pvctl/internal/k8s"
	"github.com/yehlo/nx-pvctl/internal/nutanix"
	"github.com/yehlo/nx-pvctl/internal/transform"
	"github.com/yehlo/nx-pvctl/internal/workflow"
)

// contextDisplay returns a human-readable label for a kubeconfig context value.
// An empty string means "use the current context", so we label it accordingly.
func contextDisplay(c string) string {
	if c == "" {
		return "current context"
	}
	return c
}

// resolveNutanixClient reads CSI configuration and secrets from the given Kubernetes
// client and returns the appropriate NutanixClient (PE or PC mode).
//
// peUUID is the PE cluster UUID extracted from the source PV (or the --pe-cluster-uuid
// flag for import). It is used to select the correct credential when multiple
// pe-secret-N secrets exist.
//
// secretName / secretNamespace come from --pe-credential-secret[--namespace]: when
// set, that specific secret is read and used directly, skipping auto-probe entirely.
func resolveNutanixClient(
	ctx context.Context,
	kclient kubernetes.Interface,
	peUUID string,
	secretName string,
	secretNamespace string,
) (nutanix.Client, k8sclient.CSIMode, error) {
	mode, err := k8sclient.GetMode(ctx, kclient)
	if err != nil {
		return nil, "", fmt.Errorf("detect CSI mode: %w", err)
	}

	fmt.Printf("  CSI mode: %s\n", mode)

	switch mode {
	case k8sclient.CSIModePC:
		cred, err := k8sclient.GetPCCredential(ctx, kclient)
		if err != nil {
			return nil, "", err
		}
		fmt.Printf("  Using PC credential: %s:%s\n", cred.Endpoint, cred.Port)
		client, err := nutanix.NewClient(k8sclient.CSIModePC, []*k8sclient.NutanixCredential{cred})
		if err != nil {
			return nil, "", fmt.Errorf("build PC Nutanix client: %w", err)
		}
		return client, mode, nil

	default: // CSIModePE
		// Manual override: read the user-specified secret directly.
		if secretName != "" {
			fmt.Printf("  Reading PE credential from secret %s/%s (--pe-credential-secret)...\n", secretNamespace, secretName)
			override, err := k8sclient.GetPECredentialFromSecret(ctx, kclient, secretName, secretNamespace)
			if err != nil {
				return nil, "", fmt.Errorf("read --pe-credential-secret %s/%s: %w", secretNamespace, secretName, err)
			}
			client, err := nutanix.NewClientForPEUUID(peUUID, nil, override)
			if err != nil {
				return nil, "", fmt.Errorf("build PE Nutanix client: %w", err)
			}
			return client, mode, nil
		}

		// Auto: collect all pe-secret-N and probe if more than one.
		creds, err := k8sclient.GetPECredentials(ctx, kclient)
		if err != nil {
			return nil, "", err
		}
		fmt.Printf("  Found %d PE secret(s)\n", len(creds))
		client, err := nutanix.NewClientForPEUUID(peUUID, creds, nil)
		if err != nil {
			return nil, "", fmt.Errorf("build PE Nutanix client: %w", err)
		}
		return client, mode, nil
	}
}

// populateTargetClusterInfo fills TargetCSILease, TargetK8sClusterID, and other
// target-cluster fields on opts by querying the target Kubernetes cluster.
func populateTargetClusterInfo(ctx context.Context, opts *workflow.Options, tgtClient kubernetes.Interface) error {
	fmt.Printf("Reading target cluster info...\n")

	lease, err := k8sclient.GetCSILease(ctx, tgtClient)
	if err != nil {
		fmt.Fprintf(os.Stderr, "  Warning: could not get CSI lease: %v (leaving blank)\n", err)
	} else {
		fmt.Printf("  CSI provisioner identity (lease): %s\n", lease)
	}
	opts.TargetCSILease = lease

	uid, err := k8sclient.GetKubeSystemUID(ctx, tgtClient)
	if err != nil {
		fmt.Fprintf(os.Stderr, "  Warning: could not get kube-system UID: %v\n", err)
	} else {
		fmt.Printf("  K8s cluster ID (kube-system UID): %s\n", uid)
	}
	opts.TargetK8sClusterID = uid

	opts.TargetCSIVersion = "v3.6.0"
	opts.TargetDeploymentType = "non-bare-metal"

	initCfg, err := k8sclient.GetInitConfig(ctx, tgtClient)
	if err == nil && initCfg.KubernetesClusterDeploymentType != "" {
		opts.TargetDeploymentType = initCfg.KubernetesClusterDeploymentType
	}
	fmt.Printf("  Deployment type: %s\n", opts.TargetDeploymentType)
	return nil
}

// resolvePEAndPCUUIDs determines the PE and PC cluster UUIDs needed for the new PV's
// nodeAffinity and volumeAttributes, based on the source PV and target mode.
func resolvePEAndPCUUIDs(
	ctx context.Context,
	opts *workflow.Options,
	sourcePV *corev1.PersistentVolume,
	srcMode, tgtMode k8sclient.CSIMode,
	tgtClient kubernetes.Interface,
	srcNtnxClient nutanix.Client,
	tgtNtnxClient nutanix.Client,
) error {
	fmt.Printf("Resolving cluster UUIDs for new PV...\n")

	peUUID := transform.ExtractPEClusterUUIDFromPV(sourcePV)
	if peUUID == "" {
		return fmt.Errorf("could not determine PE cluster UUID from source PV %q", sourcePV.Name)
	}
	opts.TargetPEClusterUUID = peUUID
	_ = srcNtnxClient

	// Log where the PE UUID came from
	if sourcePV.Spec.CSI != nil {
		if ref, ok := sourcePV.Spec.CSI.VolumeAttributes["peClusterRef"]; ok && ref != "" {
			fmt.Printf("  PE cluster UUID: %s (from volumeAttributes.peClusterRef)\n", peUUID)
		} else {
			fmt.Printf("  PE cluster UUID: %s (from nodeAffinity)\n", peUUID)
		}
	}

	if tgtMode != k8sclient.CSIModePC {
		return nil
	}

	// PC UUID needed for PC-mode target
	// First: try to read from source PV if it was also PC mode
	if srcMode == k8sclient.CSIModePC {
		pcUUID := transform.ExtractPCClusterUUIDFromPV(sourcePV)
		if pcUUID != "" {
			opts.TargetPCClusterUUID = pcUUID
			fmt.Printf("  PC cluster UUID: %s (from source PV nodeAffinity)\n", pcUUID)
			return nil
		}
	}

	// Otherwise query the target Nutanix PC for its cluster UUID
	if tgtNtnxClient == nil {
		return fmt.Errorf("PC cluster UUID required but no target Nutanix client available")
	}
	fmt.Printf("  Querying target Nutanix PC for cluster UUID...\n")
	cl, err := tgtNtnxClient.GetCluster()
	if err != nil {
		return fmt.Errorf("get PC cluster UUID: %w", err)
	}
	opts.TargetPCClusterUUID = cl.UUID
	fmt.Printf("  PC cluster UUID: %s (queried from Nutanix PC)\n", cl.UUID)
	return nil
}
