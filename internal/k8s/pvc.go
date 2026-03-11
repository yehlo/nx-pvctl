package k8s

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// GetPVC retrieves a PersistentVolumeClaim by namespace and name.
func GetPVC(ctx context.Context, client kubernetes.Interface, namespace, name string) (*corev1.PersistentVolumeClaim, error) {
	pvc, err := client.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if errors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get PVC %q/%q: %w", namespace, name, err)
	}
	return pvc, nil
}

// CreatePVC creates a new PersistentVolumeClaim.
func CreatePVC(ctx context.Context, client kubernetes.Interface, pvc *corev1.PersistentVolumeClaim) (*corev1.PersistentVolumeClaim, error) {
	created, err := client.CoreV1().PersistentVolumeClaims(pvc.Namespace).Create(ctx, pvc, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("create PVC %q/%q: %w", pvc.Namespace, pvc.Name, err)
	}
	return created, nil
}

// DeletePVC deletes a PVC by namespace and name.
func DeletePVC(ctx context.Context, client kubernetes.Interface, namespace, name string) error {
	err := client.CoreV1().PersistentVolumeClaims(namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !errors.IsNotFound(err) {
		return fmt.Errorf("delete PVC %q/%q: %w", namespace, name, err)
	}
	return nil
}

// RecreatePVCWithVolumeName deletes the existing PVC and recreates it with spec.volumeName set
// to pvName. This is necessary because spec.volumeName is immutable once set.
// It returns the newly created PVC so callers can display or process it.
func RecreatePVCWithVolumeName(ctx context.Context, client kubernetes.Interface, namespace, pvcName, pvName string) (*corev1.PersistentVolumeClaim, error) {
	existing, err := client.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, pvcName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get PVC %q/%q for recreation: %w", namespace, pvcName, err)
	}

	// Build a clean copy: clear server-managed fields and set the new volume binding.
	updated := existing.DeepCopy()
	updated.ResourceVersion = ""
	updated.UID = ""
	updated.Generation = 0
	updated.CreationTimestamp = metav1.Time{}
	updated.Status = corev1.PersistentVolumeClaimStatus{}
	updated.Spec.VolumeName = pvName

	if err := client.CoreV1().PersistentVolumeClaims(namespace).Delete(ctx, pvcName, metav1.DeleteOptions{}); err != nil && !errors.IsNotFound(err) {
		return nil, fmt.Errorf("delete PVC %q/%q before recreation: %w", namespace, pvcName, err)
	}

	// Wait up to 30 s for the PVC to disappear before recreating.
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		_, err := client.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, pvcName, metav1.GetOptions{})
		if errors.IsNotFound(err) {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}

	created, err := client.CoreV1().PersistentVolumeClaims(namespace).Create(ctx, updated, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("create PVC %q/%q: %w", namespace, pvcName, err)
	}
	return created, nil
}

// ScaledWorkload records a workload controller that was scaled down to 0, together with
// the replica count it held before the scale-down so it can be restored later.
type ScaledWorkload struct {
	Kind      string
	Name      string
	Namespace string
	// Previous is the replica count before scale-down; 0 for bare pods (not restorable).
	Previous int32
}

// ScaleDownWorkloadsForPVC scales to 0 all workload owners (Deployments, StatefulSets) whose
// pods reference the given PVC, and deletes any bare pods. It then waits up to 2 minutes for
// all those pods to terminate. Returns the list of scaled workloads with their previous replica
// counts so callers can offer to restore them.
func ScaleDownWorkloadsForPVC(ctx context.Context, client kubernetes.Interface, namespace, pvcName string) ([]*ScaledWorkload, error) {
	pods, err := ListPodsUsingPVC(ctx, client, namespace, pvcName)
	if err != nil {
		return nil, fmt.Errorf("list pods for PVC %q/%q: %w", namespace, pvcName, err)
	}
	if len(pods) == 0 {
		return nil, nil
	}

	// Collect unique owners to scale down.
	type ownerKey struct{ kind, name string }
	seen := map[ownerKey]bool{}
	var scaled []*ScaledWorkload

	allPods, err := client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list pods in %q: %w", namespace, err)
	}
	podSet := map[string]corev1.Pod{}
	for _, p := range allPods.Items {
		podSet[p.Name] = p
	}

	for _, podName := range pods {
		pod, ok := podSet[podName]
		if !ok {
			continue
		}

		// Walk up the owner chain to find the top-level workload controller.
		kind, ownerName := topLevelOwner(ctx, client, namespace, pod.OwnerReferences)

		key := ownerKey{kind, ownerName}
		if seen[key] {
			continue
		}
		seen[key] = true

		switch kind {
		case "StatefulSet":
			sts, err := client.AppsV1().StatefulSets(namespace).Get(ctx, ownerName, metav1.GetOptions{})
			if err != nil {
				return scaled, fmt.Errorf("get StatefulSet %q: %w", ownerName, err)
			}
			prev := int32(1)
			if sts.Spec.Replicas != nil {
				prev = *sts.Spec.Replicas
			}
			_, err = client.AppsV1().StatefulSets(namespace).Patch(ctx, ownerName,
				types.MergePatchType, []byte(`{"spec":{"replicas":0}}`), metav1.PatchOptions{})
			if err != nil {
				return scaled, fmt.Errorf("scale StatefulSet %q to 0: %w", ownerName, err)
			}
			fmt.Printf("  Scaled StatefulSet/%s from %d to 0 replicas\n", ownerName, prev)
			scaled = append(scaled, &ScaledWorkload{Kind: "StatefulSet", Name: ownerName, Namespace: namespace, Previous: prev})

		case "Deployment":
			dep, err := client.AppsV1().Deployments(namespace).Get(ctx, ownerName, metav1.GetOptions{})
			if err != nil {
				return scaled, fmt.Errorf("get Deployment %q: %w", ownerName, err)
			}
			prev := int32(1)
			if dep.Spec.Replicas != nil {
				prev = *dep.Spec.Replicas
			}
			_, err = client.AppsV1().Deployments(namespace).Patch(ctx, ownerName,
				types.MergePatchType, []byte(`{"spec":{"replicas":0}}`), metav1.PatchOptions{})
			if err != nil {
				return scaled, fmt.Errorf("scale Deployment %q to 0: %w", ownerName, err)
			}
			fmt.Printf("  Scaled Deployment/%s from %d to 0 replicas\n", ownerName, prev)
			scaled = append(scaled, &ScaledWorkload{Kind: "Deployment", Name: ownerName, Namespace: namespace, Previous: prev})

		default:
			// Bare pod or unrecognised owner — delete the pod directly (not restorable).
			err = client.CoreV1().Pods(namespace).Delete(ctx, podName, metav1.DeleteOptions{})
			if err != nil && !errors.IsNotFound(err) {
				return scaled, fmt.Errorf("delete pod %q: %w", podName, err)
			}
			fmt.Printf("  Deleted Pod/%s\n", podName)
			scaled = append(scaled, &ScaledWorkload{Kind: "Pod", Name: podName, Namespace: namespace, Previous: 0})
		}
	}

	// Wait for pods to terminate (up to 2 minutes).
	fmt.Printf("  Waiting for pods to terminate (timeout 2m)...\n")
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		remaining, _ := ListPodsUsingPVC(ctx, client, namespace, pvcName)
		if len(remaining) == 0 {
			fmt.Printf("  All pods terminated.\n")
			return scaled, nil
		}
		time.Sleep(3 * time.Second)
	}
	return scaled, fmt.Errorf("timed out waiting for pods using PVC %q/%q to terminate", namespace, pvcName)
}

// ScaleUpWorkloads restores each workload to the replica count recorded before it was scaled down.
// Bare pods (Kind == "Pod") are skipped since they cannot be recreated from a replica count.
func ScaleUpWorkloads(ctx context.Context, client kubernetes.Interface, workloads []*ScaledWorkload) error {
	for _, w := range workloads {
		patch := []byte(fmt.Sprintf(`{"spec":{"replicas":%d}}`, w.Previous))
		var err error
		switch w.Kind {
		case "StatefulSet":
			_, err = client.AppsV1().StatefulSets(w.Namespace).Patch(ctx, w.Name,
				types.MergePatchType, patch, metav1.PatchOptions{})
		case "Deployment":
			_, err = client.AppsV1().Deployments(w.Namespace).Patch(ctx, w.Name,
				types.MergePatchType, patch, metav1.PatchOptions{})
		default:
			fmt.Printf("  Skipping %s/%s — bare pods cannot be automatically restored\n", w.Kind, w.Name)
			continue
		}
		if err != nil {
			return fmt.Errorf("scale %s %q back to %d: %w", w.Kind, w.Name, w.Previous, err)
		}
		fmt.Printf("  Scaled %s/%s back to %d replica(s)\n", w.Kind, w.Name, w.Previous)
	}
	return nil
}

// topLevelOwner traverses ownerReferences upward and returns the kind and name of the
// top-level workload controller (StatefulSet, Deployment), or ("Pod", podName) for bare pods.
func topLevelOwner(ctx context.Context, client kubernetes.Interface, namespace string, owners []metav1.OwnerReference) (string, string) {
	for _, ref := range owners {
		switch ref.Kind {
		case "StatefulSet":
			return "StatefulSet", ref.Name
		case "Deployment":
			return "Deployment", ref.Name
		case "ReplicaSet":
			// Resolve ReplicaSet → Deployment
			rs, err := client.AppsV1().ReplicaSets(namespace).Get(ctx, ref.Name, metav1.GetOptions{})
			if err != nil {
				return "ReplicaSet", ref.Name
			}
			kind, name := topLevelOwner(ctx, client, namespace, rs.OwnerReferences)
			return kind, name
		}
	}
	return "Pod", ""
}

// ListPodsUsingPVC returns all pod names in all namespaces that reference the given PVC.
func ListPodsUsingPVC(ctx context.Context, client kubernetes.Interface, namespace, pvcName string) ([]string, error) {
	pods, err := client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list pods in namespace %q: %w", namespace, err)
	}
	var result []string
	for _, pod := range pods.Items {
		for _, vol := range pod.Spec.Volumes {
			if vol.PersistentVolumeClaim != nil && vol.PersistentVolumeClaim.ClaimName == pvcName {
				result = append(result, pod.Name)
				break
			}
		}
	}
	return result, nil
}
