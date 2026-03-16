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

	volumesApi "github.com/nutanix/ntnx-api-golang-clients/volumes-go-client/v4/api"
	volumesClient "github.com/nutanix/ntnx-api-golang-clients/volumes-go-client/v4/client"
	volumesModels "github.com/nutanix/ntnx-api-golang-clients/volumes-go-client/v4/models/volumes/v4/config"
)

// pcClient implements Client using the v4 volumes SDK for PC mode, with v2 REST for clone.
type pcClient struct {
	volumeGroupsAPI *volumesApi.VolumeGroupsApi
	// apiVersion is the version negotiated with the server (e.g. "v4.1").
	// When it differs from the SDK's built-in "v4.2" we bypass the SDK and
	// make raw HTTP calls so the correct versioned path is used.
	apiVersion string
	// v4RootURL is "https://<host>:<port>" used to construct raw v4 paths.
	v4RootURL string
	// v2 HTTP for clone and cluster info (GetCluster not available / simpler via v2)
	v2BaseURL  string
	username   string
	password   string
	httpClient *http.Client
}

const sdkV4Version = "v4.2"

func newPCClient(endpoint, port, username, password string) (*pcClient, error) {
	portInt := 9440
	fmt.Sscan(port, &portInt) //nolint:errcheck

	// volumes-go-client/v4
	vc := volumesClient.NewApiClient()
	vc.Host = endpoint
	vc.Port = portInt
	vc.Username = username
	vc.Password = password
	vc.VerifySSL = false
	// The v4 SDK does not read proxy env vars automatically; populate its Proxy
	// struct from the standard HTTPS_PROXY / HTTP_PROXY / NO_PROXY env vars.
	if p := sdkProxyForHost(endpoint); p != nil {
		vc.Proxy = p
	}

	transport := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
		Proxy:           http.ProxyFromEnvironment,
	}
	hc := &http.Client{
		Timeout:   60 * time.Second,
		Transport: transport,
	}

	c := &pcClient{
		volumeGroupsAPI: volumesApi.NewVolumeGroupsApi(vc),
		v4RootURL:       fmt.Sprintf("https://%s:%s", endpoint, port),
		v2BaseURL:       fmt.Sprintf("https://%s:%s%s", endpoint, port, v2BasePath),
		username:        username,
		password:        password,
		httpClient:      hc,
	}

	// Probe the actual server version. The v4 SDK is built against v4.2 and
	// refuses to negotiate down below that minimum, so we detect it ourselves
	// and store the version for use in raw HTTP calls when needed.
	if ver := c.probeV4Version(); ver != "" && ver != sdkV4Version {
		fmt.Printf("  PC API version: %s (SDK default %s); using raw HTTP for v4 calls\n", ver, sdkV4Version)
		c.apiVersion = ver
	}

	return c, nil
}

// probeV4Version calls OPTIONS /api/volumes/unversioned/info and returns the
// server's highest supported API version string (e.g. "v4.1"), or "" on error.
func (c *pcClient) probeV4Version() string {
	req, err := http.NewRequest("OPTIONS", c.v4RootURL+"/api/volumes/unversioned/info", nil)
	if err != nil {
		return ""
	}
	req.SetBasicAuth(c.username, c.password)
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return ""
	}
	var body struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(data, &body); err != nil {
		return ""
	}
	return body.Data
}

// doV4HTTP makes a raw HTTP call to the v4 API at the probed version.
// path should start with "/" and be relative to /api/volumes/{version}/config,
// e.g. "/volume-groups/{uuid}".
func (c *pcClient) doV4HTTP(method, path string, body interface{}) ([]byte, error) {
	ver := c.apiVersion
	if ver == "" {
		ver = sdkV4Version
	}
	fullURL := c.v4RootURL + "/api/volumes/" + ver + "/config" + path
	var reqBody io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reqBody = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, fullURL, reqBody)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(c.username, c.password)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	respData, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Nutanix v4 %s %s: HTTP %d: %s", method, path, resp.StatusCode, string(respData))
	}
	return respData, nil
}

// sdkProxyForHost returns a populated *volumesClient.Proxy if the standard proxy
// env vars (HTTPS_PROXY, HTTP_PROXY, NO_PROXY) indicate that requests to host
// should go through a proxy, or nil if the host is excluded or no proxy is set.
func sdkProxyForHost(host string) *volumesClient.Proxy {
	req, err := http.NewRequest("GET", "https://"+host, nil)
	if err != nil {
		return nil
	}
	proxyURL, err := http.ProxyFromEnvironment(req)
	if err != nil || proxyURL == nil {
		return nil
	}
	p := &volumesClient.Proxy{
		Scheme: proxyURL.Scheme,
		Host:   proxyURL.Hostname(),
	}
	if port := proxyURL.Port(); port != "" {
		fmt.Sscan(port, &p.Port) //nolint:errcheck
	}
	if proxyURL.User != nil {
		p.Username = proxyURL.User.Username()
		p.Password, _ = proxyURL.User.Password()
	}
	return p
}


// v4 raw response structs (used when server version < v4.2 and SDK cannot downgrade).
type v4VolumeGroupResp struct {
	Data struct {
		ExtID       string `json:"extId"`
		Name        string `json:"name"`
		Description string `json:"description"`
	} `json:"data"`
}

type v4VolumeDiskItem struct {
	ExtID         string `json:"extId"`
	DiskSizeBytes int64  `json:"diskSizeBytes"`
}

type v4VolumeDisksResp struct {
	Data []v4VolumeDiskItem `json:"data"`
}

// GetVolumeGroup retrieves VG metadata by UUID.
// Uses raw v4 HTTP when the server version is below v4.2 (SDK minimum), otherwise uses the SDK.
func (c *pcClient) GetVolumeGroup(vgUUID string) (*VolumeGroup, error) {
	if c.apiVersion != "" {
		data, err := c.doV4HTTP("GET", "/volume-groups/"+vgUUID, nil)
		if err != nil {
			return nil, fmt.Errorf("GetVolumeGroup %s: %w", vgUUID, err)
		}
		var resp v4VolumeGroupResp
		if err := json.Unmarshal(data, &resp); err != nil {
			return nil, fmt.Errorf("parse VolumeGroup response: %w", err)
		}
		return &VolumeGroup{UUID: resp.Data.ExtID, Name: resp.Data.Name, Description: resp.Data.Description}, nil
	}

	resp, err := c.volumeGroupsAPI.GetVolumeGroupById(&vgUUID, nil)
	if err != nil {
		return nil, fmt.Errorf("GetVolumeGroupById %s: %w", vgUUID, err)
	}
	vgRaw := resp.GetData()
	if vgRaw == nil {
		return nil, fmt.Errorf("VolumeGroup %s not found", vgUUID)
	}
	vg, ok := vgRaw.(volumesModels.VolumeGroup)
	if !ok {
		return nil, fmt.Errorf("unexpected response type for VolumeGroup %s", vgUUID)
	}
	return &VolumeGroup{UUID: ptrStr(vg.ExtId), Name: ptrStr(vg.Name), Description: ptrStr(vg.Description)}, nil
}

// ListVolumeDisks returns the virtual disks of a VG.
// Uses raw v4 HTTP when the server version is below v4.2 (SDK minimum), otherwise uses the SDK.
func (c *pcClient) ListVolumeDisks(vgUUID string) ([]VolumeDisk, error) {
	if c.apiVersion != "" {
		data, err := c.doV4HTTP("GET", "/volume-groups/"+vgUUID+"/disks", nil)
		if err != nil {
			return nil, fmt.Errorf("ListVolumeDisks %s: %w", vgUUID, err)
		}
		var resp v4VolumeDisksResp
		if err := json.Unmarshal(data, &resp); err != nil {
			return nil, fmt.Errorf("parse volume disks response: %w", err)
		}
		disks := make([]VolumeDisk, 0, len(resp.Data))
		for _, d := range resp.Data {
			disks = append(disks, VolumeDisk{UUID: d.ExtID, DiskSizeBytes: d.DiskSizeBytes})
		}
		return disks, nil
	}

	resp, err := c.volumeGroupsAPI.ListVolumeDisksByVolumeGroupId(&vgUUID, nil, nil, nil, nil, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("ListVolumeDisksByVolumeGroupId %s: %w", vgUUID, err)
	}
	raw := resp.GetData()
	if raw == nil {
		return nil, nil
	}
	disksRaw, ok := raw.([]volumesModels.VolumeDisk)
	if !ok {
		return nil, fmt.Errorf("unexpected response type for volume disks of VG %s", vgUUID)
	}
	result := make([]VolumeDisk, 0, len(disksRaw))
	for _, d := range disksRaw {
		extID := ptrStr(d.ExtId)
		var sizeBytes int64
		if d.DiskSizeBytes != nil {
			sizeBytes = *d.DiskSizeBytes
		}
		result = append(result, VolumeDisk{UUID: extID, DiskSizeBytes: sizeBytes})
	}
	return result, nil
}

// CloneVolumeGroup clones via the v2 REST API (not available in v4).
func (c *pcClient) CloneVolumeGroup(vgUUID, cloneName string) (string, error) {
	body := map[string]string{"name": cloneName}
	data, err := c.doV2HTTP("POST", "/volume_groups/"+vgUUID+"/clone", body)
	if err != nil {
		return "", err
	}
	var cr struct {
		TaskUUID string `json:"task_uuid"`
	}
	if err := json.Unmarshal(data, &cr); err != nil {
		return "", fmt.Errorf("parse clone response: %w", err)
	}
	return c.waitForV2Task(cr.TaskUUID, "VolumeGroup")
}

// ListVMAttachments returns VMs attached to a VG.
// Uses the v2 REST fallback (GET /volume_groups/{uuid}) because
// ListVmAttachmentsByVolumeGroupId in the v4 SDK is deprecated with no replacement.
func (c *pcClient) ListVMAttachments(vgUUID string) ([]VMAttachment, error) {
	data, err := c.doV2HTTP("GET", "/volume_groups/"+vgUUID, nil)
	if err != nil {
		return nil, fmt.Errorf("get VG %s for VM attachments: %w", vgUUID, err)
	}
	var vg struct {
		AttachmentList []struct {
			VMUUID string `json:"vm_uuid"`
		} `json:"attachment_list"`
	}
	if err := json.Unmarshal(data, &vg); err != nil {
		return nil, fmt.Errorf("parse VG response for VM attachments: %w", err)
	}
	result := make([]VMAttachment, 0, len(vg.AttachmentList))
	for _, a := range vg.AttachmentList {
		result = append(result, VMAttachment{VMUUID: a.VMUUID})
	}
	return result, nil
}

// DetachVM detaches a VM from a VG.
// Uses raw v4 HTTP when the server version is below v4.2 (SDK minimum), otherwise uses the SDK.
func (c *pcClient) DetachVM(vgUUID, vmUUID string) error {
	if c.apiVersion != "" {
		_, err := c.doV4HTTP("POST",
			"/volume-groups/"+vgUUID+"/$actions/detach-vm",
			map[string]string{"extId": vmUUID})
		if err != nil && strings.Contains(strings.ToLower(err.Error()), "not attached") {
			return nil
		}
		return err
	}

	body := volumesModels.VmAttachment{ExtId: &vmUUID}
	_, err := c.volumeGroupsAPI.DetachVm(&vgUUID, &body)
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "not attached") {
		return nil
	}
	return err
}

// GetCluster returns the PC cluster info. Uses the v4 clustermgmt SDK to list clusters
// and falls back to v2 REST for the cluster UUID.
func (c *pcClient) GetCluster() (*Cluster, error) {
	// Use the v2 REST endpoint — /cluster on PC returns the PC cluster info
	data, err := c.doV2HTTP("GET", "/cluster", nil)
	if err != nil {
		return nil, err
	}
	var cl struct {
		UUID string `json:"cluster_uuid"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(data, &cl); err != nil {
		return nil, fmt.Errorf("parse cluster: %w", err)
	}
	return &Cluster{UUID: cl.UUID, Name: cl.Name}, nil
}

// doV2HTTP makes a raw v2 REST call (for clone and cluster info).
func (c *pcClient) doV2HTTP(method, path string, body interface{}) ([]byte, error) {
	var reqBody io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reqBody = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, c.v2BaseURL+path, reqBody)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(c.username, c.password)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respData, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Nutanix v2 %s %s: HTTP %d: %s", method, path, resp.StatusCode, string(respData))
	}
	return respData, nil
}

func (c *pcClient) waitForV2Task(taskUUID, entityType string) (string, error) {
	fmt.Printf("  Task %s (polling every %s, timeout %s)\n", taskUUID, taskPollInterval, taskTimeout)
	start := time.Now()
	deadline := start.Add(taskTimeout)
	for time.Now().Before(deadline) {
		time.Sleep(taskPollInterval)
		data, err := c.doV2HTTP("GET", "/tasks/"+taskUUID, nil)
		if err != nil {
			return "", err
		}
		var task struct {
			ProgressStatus string `json:"progress_status"`
			EntityList     []struct {
				EntityType string `json:"entity_type"`
				EntityID   string `json:"entity_id"`
			} `json:"entity_list"`
			ErrorDetail string `json:"error_detail"`
		}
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

func ptrStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
