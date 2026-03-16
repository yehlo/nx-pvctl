package transform

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	labelPEUUID  = "csi.nutanix.com/prism-element-uuid"
	labelPCUUID  = "csi.nutanix.com/prism-central-uuid"
	csiDriver    = "csi.nutanix.com"
	attrPERef    = "peClusterRef"
	attrUnified  = "isVolDeployedUsingUnifiedCSIDriver"
	attrProvID   = "storage.kubernetes.io/csiProvisionerIdentity"
	attrDiskUUID = "hypervisorAttachedDiskUUIDs"
	attrDesc     = "description"
)

// RebuildOptions carries all the values needed to construct a new PV.
type RebuildOptions struct {
	// NewPVName is the metadata.name for the new PV.
	NewPVName string
	// NewVGUUID is the VG UUID to reference (may be a clone UUID).
	NewVGUUID string
	// NewDiskUUIDs is the comma-separated hypervisor disk UUID(s) for the new VG.
	NewDiskUUIDs string
	// ProvisionerIdentity is the target cluster's CSI lease value.
	ProvisionerIdentity string
	// PEClusterUUID is the Prism Element cluster UUID (always required).
	PEClusterUUID string
	// PCClusterUUID is the Prism Central cluster UUID (required for PC mode target).
	PCClusterUUID string
	// TargetMode is the mode the new PV should be built for.
	TargetMode string // "PC" or "PE"
	// K8sClusterID is the kube-system namespace UID (used in PE mode descriptions).
	K8sClusterID string
	// CSIVersion e.g. "v3.6.0" (used in PE mode descriptions).
	CSIVersion string
	// DeploymentType e.g. "non-bare-metal" (used in PE mode descriptions).
	DeploymentType string
}

// RebuildPV constructs a new PersistentVolume based on an existing source PV and rebuild options.
// It preserves capacity, accessModes, storageClassName, volumeMode, and fsType.
func RebuildPV(source *corev1.PersistentVolume, opts RebuildOptions) (*corev1.PersistentVolume, error) {
	if source.Spec.CSI == nil {
		return nil, fmt.Errorf("source PV %q has no CSI spec", source.Name)
	}

	newPV := &corev1.PersistentVolume{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "PersistentVolume",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: opts.NewPVName,
			Annotations: map[string]string{
				"pv.kubernetes.io/provisioned-by":                          csiDriver,
				"volume.kubernetes.io/provisioner-deletion-secret-name":     "",
				"volume.kubernetes.io/provisioner-deletion-secret-namespace": "",
			},
			Finalizers: []string{
				"external-provisioner.volume.kubernetes.io/finalizer",
				"kubernetes.io/pv-protection",
				"external-attacher/csi-nutanix-com",
			},
		},
		Spec: corev1.PersistentVolumeSpec{
			AccessModes:                   source.Spec.AccessModes,
			Capacity:                      source.Spec.Capacity.DeepCopy(),
			StorageClassName:              source.Spec.StorageClassName,
			VolumeMode:                    source.Spec.VolumeMode,
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete,
		},
	}

	attrs := make(map[string]string)

	switch opts.TargetMode {
	case "PE":
		handle, err := BuildVolumeHandlePE(opts.NewVGUUID, opts.PEClusterUUID)
		if err != nil {
			return nil, err
		}
		newPV.Spec.CSI = &corev1.CSIPersistentVolumeSource{
			Driver:  csiDriver,
			FSType:  source.Spec.CSI.FSType,
			VolumeHandle: handle,
		}

		// Build PE-mode description
		desc := buildPEDescription(opts, source)
		attrs[attrDesc] = desc
		attrs[attrDiskUUID] = opts.NewDiskUUIDs
		attrs[attrUnified] = "true"
		attrs[attrProvID] = opts.ProvisionerIdentity

		// PE nodeAffinity: only prism-element-uuid
		newPV.Spec.NodeAffinity = buildNodeAffinity(opts.PEClusterUUID, "")

	case "PC":
		newPV.Spec.CSI = &corev1.CSIPersistentVolumeSource{
			Driver:  csiDriver,
			FSType:  source.Spec.CSI.FSType,
			VolumeHandle: BuildVolumeHandlePC(opts.NewVGUUID),
		}

		desc := buildPCDescription(opts, source)
		attrs[attrDesc] = desc
		attrs[attrDiskUUID] = opts.NewDiskUUIDs
		attrs[attrPERef] = opts.PEClusterUUID
		attrs[attrProvID] = opts.ProvisionerIdentity

		// PC nodeAffinity: both prism-element-uuid AND prism-central-uuid
		newPV.Spec.NodeAffinity = buildNodeAffinity(opts.PEClusterUUID, opts.PCClusterUUID)

	default:
		return nil, fmt.Errorf("unknown target mode %q", opts.TargetMode)
	}

	newPV.Spec.CSI.VolumeAttributes = attrs
	return newPV, nil
}

// RebuildFromImport constructs a PV for a VG that has no existing K8s PV.
func RebuildFromImport(opts RebuildOptions, capacityBytes int64, fsType, storageClass, accessMode, volumeMode string) (*corev1.PersistentVolume, error) {
	cap := resource.NewQuantity(capacityBytes, resource.BinarySI)
	capList := corev1.ResourceList{
		corev1.ResourceStorage: *cap,
	}

	am := corev1.ReadWriteOnce
	switch strings.ToUpper(accessMode) {
	case "RWX", "READWRITEMANY":
		am = corev1.ReadWriteMany
	case "ROX", "READONLYMANY":
		am = corev1.ReadOnlyMany
	}

	vm := corev1.PersistentVolumeFilesystem
	if strings.EqualFold(volumeMode, "Block") {
		vm = corev1.PersistentVolumeBlock
	}

	source := &corev1.PersistentVolume{
		Spec: corev1.PersistentVolumeSpec{
			Capacity:         capList,
			AccessModes:      []corev1.PersistentVolumeAccessMode{am},
			StorageClassName: storageClass,
			VolumeMode:       &vm,
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{
					Driver: csiDriver,
					FSType: fsType,
				},
			},
		},
	}
	return RebuildPV(source, opts)
}

// buildPEDescription constructs the volumeAttributes description string for PE mode.
func buildPEDescription(opts RebuildOptions, source *corev1.PersistentVolume) string {
	// Try to preserve PVC/NS from the source description if available
	pvcInfo := extractPVCInfoFromDesc(source)

	parts := []string{}
	if opts.K8sClusterID != "" {
		parts = append(parts, "K8sClusterID:"+opts.K8sClusterID)
	}
	if opts.CSIVersion != "" {
		parts = append(parts, "CSIVersion:"+opts.CSIVersion)
	}
	if opts.DeploymentType != "" {
		parts = append(parts, "DeploymentType:"+opts.DeploymentType)
	}
	if pvcInfo != "" {
		parts = append(parts, pvcInfo)
	}
	return strings.Join(parts, ", ")
}

// buildPCDescription constructs the volumeAttributes description string for PC mode.
func buildPCDescription(opts RebuildOptions, source *corev1.PersistentVolume) string {
	return extractPVCInfoFromDesc(source)
}

// extractPVCInfoFromDesc extracts "PVC:... NS:..." fragment from an existing description.
func extractPVCInfoFromDesc(source *corev1.PersistentVolume) string {
	if source.Spec.CSI == nil {
		return ""
	}
	desc := source.Spec.CSI.VolumeAttributes[attrDesc]
	// Return the PVC and NS parts if present
	for _, part := range strings.Split(desc, ",") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, "PVC:") {
			// grab everything from PVC: onward
			idx := strings.Index(desc, "PVC:")
			if idx >= 0 {
				return strings.TrimSpace(desc[idx:])
			}
		}
	}
	return desc
}

// buildNodeAffinity constructs the PV nodeAffinity for PC or PE mode.
// If pcUUID is empty, only the PE expression is added (PE mode).
func buildNodeAffinity(peUUID, pcUUID string) *corev1.VolumeNodeAffinity {
	exprs := []corev1.NodeSelectorRequirement{
		{
			Key:      labelPEUUID,
			Operator: corev1.NodeSelectorOpIn,
			Values:   []string{peUUID},
		},
	}
	if pcUUID != "" {
		exprs = append(exprs, corev1.NodeSelectorRequirement{
			Key:      labelPCUUID,
			Operator: corev1.NodeSelectorOpIn,
			Values:   []string{pcUUID},
		})
	}
	return &corev1.VolumeNodeAffinity{
		Required: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{
				{MatchExpressions: exprs},
			},
		},
	}
}

// ExtractPEClusterUUIDFromPV returns the PE cluster UUID from an existing PV's nodeAffinity or
// peClusterRef attribute, whichever is present.
func ExtractPEClusterUUIDFromPV(pv *corev1.PersistentVolume) string {
	// Try volumeAttributes.peClusterRef first (PC mode PV)
	if pv.Spec.CSI != nil {
		if ref, ok := pv.Spec.CSI.VolumeAttributes[attrPERef]; ok && ref != "" {
			return ref
		}
	}
	// Fall back to nodeAffinity prism-element-uuid (PE mode PV)
	if pv.Spec.NodeAffinity != nil && pv.Spec.NodeAffinity.Required != nil {
		for _, term := range pv.Spec.NodeAffinity.Required.NodeSelectorTerms {
			for _, expr := range term.MatchExpressions {
				if expr.Key == labelPEUUID && len(expr.Values) > 0 {
					return expr.Values[0]
				}
			}
		}
	}
	return ""
}

// ExtractPCClusterUUIDFromPV returns the PC cluster UUID from a PC-mode PV's nodeAffinity.
func ExtractPCClusterUUIDFromPV(pv *corev1.PersistentVolume) string {
	if pv.Spec.NodeAffinity == nil || pv.Spec.NodeAffinity.Required == nil {
		return ""
	}
	for _, term := range pv.Spec.NodeAffinity.Required.NodeSelectorTerms {
		for _, expr := range term.MatchExpressions {
			if expr.Key == labelPCUUID && len(expr.Values) > 0 {
				return expr.Values[0]
			}
		}
	}
	return ""
}

// IsPEModePV returns true if the PV was created in PE mode.
func IsPEModePV(pv *corev1.PersistentVolume) bool {
	if pv.Spec.CSI == nil {
		return false
	}
	_, hasUnified := pv.Spec.CSI.VolumeAttributes[attrUnified]
	return hasUnified
}
