package k8s

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// PVCPVPair holds a PersistentVolumeClaim and its bound PersistentVolume.
type PVCPVPair struct {
	PVC *corev1.PersistentVolumeClaim
	PV  *corev1.PersistentVolume
}

// ResolvePVsForStatefulSet enumerates PVCs created by the StatefulSet's
// VolumeClaimTemplates (naming convention: <template>-<stsName>-<ordinal>) and
// returns the bound PVs whose CSI driver matches driverName.
// Zero-replica StatefulSets are handled correctly because retained PVCs persist.
func ResolvePVsForStatefulSet(ctx context.Context, client kubernetes.Interface, namespace, name, driverName string) ([]*PVCPVPair, error) {
	sts, err := client.AppsV1().StatefulSets(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get StatefulSet %q/%q: %w", namespace, name, err)
	}

	if len(sts.Spec.VolumeClaimTemplates) == 0 {
		return nil, fmt.Errorf("StatefulSet %q/%q has no volumeClaimTemplates", namespace, name)
	}

	// List all PVCs in the namespace once; we'll filter by naming convention.
	pvcList, err := client.CoreV1().PersistentVolumeClaims(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list PVCs in %q: %w", namespace, err)
	}

	var pairs []*PVCPVPair
	for _, tmpl := range sts.Spec.VolumeClaimTemplates {
		prefix := tmpl.Name + "-" + name + "-"
		for i := range pvcList.Items {
			pvc := &pvcList.Items[i]
			if !strings.HasPrefix(pvc.Name, prefix) {
				continue
			}
			// Suffix must be a non-negative integer (the pod ordinal).
			suffix := strings.TrimPrefix(pvc.Name, prefix)
			if _, err := strconv.Atoi(suffix); err != nil {
				continue
			}
			pair, err := boundPair(ctx, client, pvc, driverName)
			if err != nil {
				fmt.Printf("  Warning: skipping PVC %q: %v\n", pvc.Name, err)
				continue
			}
			if pair != nil {
				pairs = append(pairs, pair)
			}
		}
	}

	if len(pairs) == 0 {
		return nil, fmt.Errorf("no bound Nutanix CSI PVCs found for StatefulSet %q/%q", namespace, name)
	}
	return pairs, nil
}

// ResolvePVsForDeployment reads the Deployment pod template, finds all
// persistentVolumeClaim volume entries, and returns their bound PVs
// whose CSI driver matches driverName.
func ResolvePVsForDeployment(ctx context.Context, client kubernetes.Interface, namespace, name, driverName string) ([]*PVCPVPair, error) {
	dep, err := client.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get Deployment %q/%q: %w", namespace, name, err)
	}

	var pairs []*PVCPVPair
	for _, vol := range dep.Spec.Template.Spec.Volumes {
		if vol.PersistentVolumeClaim == nil {
			continue
		}
		pvcName := vol.PersistentVolumeClaim.ClaimName
		pvc, err := client.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, pvcName, metav1.GetOptions{})
		if err != nil {
			fmt.Printf("  Warning: skipping PVC %q: %v\n", pvcName, err)
			continue
		}
		pair, err := boundPair(ctx, client, pvc, driverName)
		if err != nil {
			fmt.Printf("  Warning: skipping PVC %q: %v\n", pvcName, err)
			continue
		}
		if pair != nil {
			pairs = append(pairs, pair)
		}
	}

	if len(pairs) == 0 {
		return nil, fmt.Errorf("no bound Nutanix CSI PVCs found for Deployment %q/%q", namespace, name)
	}
	return pairs, nil
}

// ResolvePVsForNamespace lists all PVs whose claimRef.namespace matches namespace
// and whose spec.csi.driver == driverName.
func ResolvePVsForNamespace(ctx context.Context, client kubernetes.Interface, namespace, driverName string) ([]*PVCPVPair, error) {
	pvList, err := client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list PVs: %w", err)
	}

	var pairs []*PVCPVPair
	for i := range pvList.Items {
		pv := &pvList.Items[i]
		if pv.Spec.ClaimRef == nil || pv.Spec.ClaimRef.Namespace != namespace {
			continue
		}
		if pv.Spec.CSI == nil || pv.Spec.CSI.Driver != driverName {
			continue
		}
		if pv.Status.Phase != corev1.VolumeBound {
			fmt.Printf("  Skipping PV %q: not bound (phase: %s)\n", pv.Name, pv.Status.Phase)
			continue
		}
		pvc, err := client.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, pv.Spec.ClaimRef.Name, metav1.GetOptions{})
		if err != nil {
			fmt.Printf("  Warning: skipping PV %q: could not get PVC %q: %v\n", pv.Name, pv.Spec.ClaimRef.Name, err)
			continue
		}
		pvCopy := pv
		pairs = append(pairs, &PVCPVPair{PVC: pvc, PV: pvCopy})
	}

	if len(pairs) == 0 {
		return nil, fmt.Errorf("no bound Nutanix CSI PVs found in namespace %q", namespace)
	}
	return pairs, nil
}

// boundPair looks up the PV bound to pvc, validates the driver, and returns the pair.
// Returns (nil, nil) when the PVC is unbound or the driver does not match (with a warning).
func boundPair(ctx context.Context, client kubernetes.Interface, pvc *corev1.PersistentVolumeClaim, driverName string) (*PVCPVPair, error) {
	if pvc.Spec.VolumeName == "" {
		fmt.Printf("  Skipping PVC %q/%q: not yet bound\n", pvc.Namespace, pvc.Name)
		return nil, nil
	}
	pv, err := client.CoreV1().PersistentVolumes().Get(ctx, pvc.Spec.VolumeName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get PV %q: %w", pvc.Spec.VolumeName, err)
	}
	if pv.Spec.CSI == nil || pv.Spec.CSI.Driver != driverName {
		actualDriver := "<none>"
		if pv.Spec.CSI != nil {
			actualDriver = pv.Spec.CSI.Driver
		}
		fmt.Printf("  Skipping PV %q: driver %q does not match %q\n", pv.Name, actualDriver, driverName)
		return nil, nil
	}
	return &PVCPVPair{PVC: pvc, PV: pv}, nil
}
