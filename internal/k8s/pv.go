package k8s

import (
	"context"
	"encoding/json"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// GetPV retrieves a PersistentVolume by name.
func GetPV(ctx context.Context, client kubernetes.Interface, name string) (*corev1.PersistentVolume, error) {
	pv, err := client.CoreV1().PersistentVolumes().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get PV %q: %w", name, err)
	}
	return pv, nil
}

// CreatePV creates a new PersistentVolume.
func CreatePV(ctx context.Context, client kubernetes.Interface, pv *corev1.PersistentVolume) (*corev1.PersistentVolume, error) {
	created, err := client.CoreV1().PersistentVolumes().Create(ctx, pv, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("create PV %q: %w", pv.Name, err)
	}
	return created, nil
}

// PatchReclaimPolicy patches an existing PV's reclaim policy in-place.
func PatchReclaimPolicy(ctx context.Context, client kubernetes.Interface, pvName string, policy corev1.PersistentVolumeReclaimPolicy) error {
	patch := map[string]interface{}{
		"spec": map[string]interface{}{
			"persistentVolumeReclaimPolicy": string(policy),
		},
	}
	data, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	_, err = client.CoreV1().PersistentVolumes().Patch(
		ctx, pvName, types.MergePatchType, data, metav1.PatchOptions{},
	)
	if err != nil {
		return fmt.Errorf("patch reclaim policy on PV %q: %w", pvName, err)
	}
	return nil
}
