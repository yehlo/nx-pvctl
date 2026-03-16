package nutanix

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const v2BasePath = "/PrismGateway/services/rest/v2.0"

// peClient implements Client against a Prism Element v2 REST endpoint.
type peClient struct {
	baseURL  string
	username string
	password string
	http     *http.Client
}

func newPEClient(endpoint, port, username, password string) *peClient {
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
		Proxy:           http.ProxyFromEnvironment,
	}
	return &peClient{
		baseURL:  fmt.Sprintf("https://%s:%s%s", endpoint, port, v2BasePath),
		username: username,
		password: password,
		http: &http.Client{
			Timeout:   60 * time.Second,
			Transport: transport,
		},
	}
}

func (c *peClient) doHTTP(method, path string, body interface{}) ([]byte, error) {
	var reqBody io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reqBody = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, c.baseURL+path, reqBody)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(c.username, c.password)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respData, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Nutanix API %s %s: HTTP %d: %s", method, path, resp.StatusCode, string(respData))
	}
	return respData, nil
}

// v2 response structs
type v2VolumeGroup struct {
	UUID           string          `json:"uuid"`
	Name           string          `json:"name"`
	Description    string          `json:"description"`
	DiskList       []v2Disk        `json:"disk_list"`
	AttachmentList []v2Attachment  `json:"attachment_list"`
}

// v2Disk represents a single disk inside a VolumeGroup (disk_list[]).
type v2Disk struct {
	VMDiskUUID      string `json:"vmdisk_uuid"`
	VMDiskSizeBytes int64  `json:"vmdisk_size_bytes"`
}

// v2Attachment represents an iSCSI/VM attachment (attachment_list[]).
type v2Attachment struct {
	VMUUID string `json:"vm_uuid"`
}

type v2CloneResp struct {
	TaskUUID string `json:"task_uuid"`
}

type v2Task struct {
	ProgressStatus string         `json:"progress_status"`
	EntityList     []v2TaskEntity `json:"entity_list"`
	ErrorDetail    string         `json:"error_detail"`
}

type v2TaskEntity struct {
	EntityType string `json:"entity_type"`
	EntityID   string `json:"entity_id"`
}

type v2ClusterInfo struct {
	UUID string `json:"cluster_uuid"`
	Name string `json:"name"`
}

func (c *peClient) getVG(vgUUID string) (*v2VolumeGroup, error) {
	data, err := c.doHTTP("GET", "/volume_groups/"+vgUUID, nil)
	if err != nil {
		return nil, err
	}
	var vg v2VolumeGroup
	if err := json.Unmarshal(data, &vg); err != nil {
		return nil, fmt.Errorf("parse VG response: %w", err)
	}
	return &vg, nil
}

func (c *peClient) GetVolumeGroup(vgUUID string) (*VolumeGroup, error) {
	vg, err := c.getVG(vgUUID)
	if err != nil {
		return nil, err
	}
	var totalBytes int64
	for _, d := range vg.DiskList {
		totalBytes += d.VMDiskSizeBytes
	}
	return &VolumeGroup{
		UUID:        vg.UUID,
		Name:        vg.Name,
		Description: vg.Description,
		SizeBytes:   totalBytes,
	}, nil
}

// ListVolumeDisks returns the disks of a VG.
// Disk info is embedded in the VG object itself (disk_list); there is no separate endpoint.
func (c *peClient) ListVolumeDisks(vgUUID string) ([]VolumeDisk, error) {
	vg, err := c.getVG(vgUUID)
	if err != nil {
		return nil, err
	}
	disks := make([]VolumeDisk, 0, len(vg.DiskList))
	for _, d := range vg.DiskList {
		disks = append(disks, VolumeDisk{UUID: d.VMDiskUUID, DiskSizeBytes: d.VMDiskSizeBytes})
	}
	return disks, nil
}

func (c *peClient) CloneVolumeGroup(vgUUID, cloneName string) (string, error) {
	body := map[string]string{"name": cloneName}
	data, err := c.doHTTP("POST", "/volume_groups/"+vgUUID+"/clone", body)
	if err != nil {
		return "", err
	}
	var cr v2CloneResp
	if err := json.Unmarshal(data, &cr); err != nil {
		return "", fmt.Errorf("parse clone response: %w", err)
	}
	return c.waitForTask(cr.TaskUUID, "VolumeGroup")
}

func (c *peClient) ListVMAttachments(vgUUID string) ([]VMAttachment, error) {
	vg, err := c.getVG(vgUUID)
	if err != nil {
		return nil, err
	}
	attachments := make([]VMAttachment, 0, len(vg.AttachmentList))
	for _, a := range vg.AttachmentList {
		attachments = append(attachments, VMAttachment{VMUUID: a.VMUUID})
	}
	return attachments, nil
}

func (c *peClient) DetachVM(vgUUID, vmUUID string) error {
	body := map[string]interface{}{"vm_uuid": vmUUID}
	_, err := c.doHTTP("POST", "/volume_groups/"+vgUUID+"/detach_vm", body)
	if err != nil && strings.Contains(err.Error(), "not attached") {
		return nil
	}
	return err
}

func (c *peClient) GetCluster() (*Cluster, error) {
	data, err := c.doHTTP("GET", "/cluster", nil)
	if err != nil {
		return nil, err
	}
	var cl v2ClusterInfo
	if err := json.Unmarshal(data, &cl); err != nil {
		return nil, fmt.Errorf("parse cluster: %w", err)
	}
	return &Cluster{UUID: cl.UUID, Name: cl.Name}, nil
}

const taskPollInterval = 3 * time.Second
const taskTimeout = 5 * time.Minute

func (c *peClient) waitForTask(taskUUID, entityType string) (string, error) {
	fmt.Printf("  Task %s (polling every %s, timeout %s)\n", taskUUID, taskPollInterval, taskTimeout)
	start := time.Now()
	deadline := start.Add(taskTimeout)
	for time.Now().Before(deadline) {
		time.Sleep(taskPollInterval)
		data, err := c.doHTTP("GET", "/tasks/"+taskUUID, nil)
		if err != nil {
			return "", err
		}
		var task v2Task
		if err := json.Unmarshal(data, &task); err != nil {
			return "", fmt.Errorf("parse task: %w", err)
		}
		status := strings.ToUpper(task.ProgressStatus)
		fmt.Printf("  [%s] %s\n", time.Since(start).Round(time.Second), status)
		switch status {
		case "SUCCEEDED":
			for _, e := range task.EntityList {
				if strings.EqualFold(e.EntityType, entityType) {
					return e.EntityID, nil
				}
			}
			return "", fmt.Errorf("task %s succeeded but no %s entity found", taskUUID, entityType)
		case "FAILED", "ABORTED":
			return "", fmt.Errorf("task %s %s: %s", taskUUID, task.ProgressStatus, task.ErrorDetail)
		}
	}
	return "", fmt.Errorf("task %s timed out after %s", taskUUID, taskTimeout)
}
