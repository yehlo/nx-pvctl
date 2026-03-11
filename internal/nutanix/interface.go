package nutanix

// VolumeGroup holds the essential fields returned by the Nutanix API.
type VolumeGroup struct {
	UUID        string
	Name        string
	Description string
	SizeBytes   int64
}

// VolumeDisk represents one virtual disk attached to a VolumeGroup.
type VolumeDisk struct {
	UUID          string
	DiskSizeBytes int64
}

// Cluster holds the essential cluster fields.
type Cluster struct {
	UUID string
	Name string
}

// VMAttachment represents a VM currently attached to a VolumeGroup.
type VMAttachment struct {
	VMUUID string
}

// Client is the interface for all Nutanix API operations used by nx-pvctl.
type Client interface {
	// GetVolumeGroup retrieves VG metadata by UUID.
	GetVolumeGroup(vgUUID string) (*VolumeGroup, error)

	// ListVolumeDisks returns the virtual disks of a VG.
	ListVolumeDisks(vgUUID string) ([]VolumeDisk, error)

	// CloneVolumeGroup clones a VG and returns the new VG UUID.
	CloneVolumeGroup(vgUUID, cloneName string) (string, error)

	// ListVMAttachments returns the VMs currently attached to a VG.
	ListVMAttachments(vgUUID string) ([]VMAttachment, error)

	// DetachVM detaches a specific VM from a VG.
	DetachVM(vgUUID, vmUUID string) error

	// GetCluster returns the cluster info for the endpoint this client connects to.
	GetCluster() (*Cluster, error)
}
