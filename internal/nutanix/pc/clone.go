package pc

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/yehlo/nx-pvctl/internal/nutanix"
)

const v2BasePath = "/PrismGateway/services/rest/v2.0"

// v2Cloner handles VG clone (and cluster GET) via v2 REST against the PC endpoint.
// Clone is not available in the v4 volumes SDK.
type v2Cloner struct {
	baseURL  string
	username string
	password string
	http     *http.Client
}

func newV2Cloner(endpoint, port, username, password string) *v2Cloner {
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
	}
	return &v2Cloner{
		baseURL:  fmt.Sprintf("https://%s:%s%s", endpoint, port, v2BasePath),
		username: username,
		password: password,
		http: &http.Client{
			Timeout:   60 * time.Second,
			Transport: transport,
		},
	}
}

func (c *v2Cloner) do(method, path string, body interface{}) ([]byte, error) {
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
		return nil, fmt.Errorf("Nutanix v2 API %s %s: HTTP %d: %s", method, path, resp.StatusCode, string(respData))
	}
	return respData, nil
}

type v2CloneResp struct {
	TaskUUID string `json:"task_uuid"`
}

type v2Task struct {
	Status      string         `json:"status"`
	EntityList  []v2TaskEntity `json:"entity_list"`
	ErrorDetail string         `json:"error_detail"`
}

type v2TaskEntity struct {
	EntityType string `json:"entity_type"`
	UUID       string `json:"uuid"`
}

type v2Cluster struct {
	UUID string `json:"cluster_uuid"`
	Name string `json:"name"`
}

func (c *v2Cloner) clone(vgUUID, cloneName string) (string, error) {
	body := map[string]string{"name": cloneName}
	data, err := c.do("POST", "/volume_groups/"+vgUUID+"/clone", body)
	if err != nil {
		return "", err
	}
	var resp v2CloneResp
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", fmt.Errorf("parse clone response: %w", err)
	}
	return c.waitForTask(resp.TaskUUID, "VolumeGroup")
}

func (c *v2Cloner) getCluster() (*nutanix.Cluster, error) {
	data, err := c.do("GET", "/cluster", nil)
	if err != nil {
		return nil, err
	}
	var cl v2Cluster
	if err := json.Unmarshal(data, &cl); err != nil {
		return nil, fmt.Errorf("parse cluster response: %w", err)
	}
	return &nutanix.Cluster{UUID: cl.UUID, Name: cl.Name}, nil
}

func (c *v2Cloner) waitForTask(taskUUID, entityType string) (string, error) {
	deadline := time.Now().Add(5 * time.Minute)
	for time.Now().Before(deadline) {
		time.Sleep(3 * time.Second)
		data, err := c.do("GET", "/tasks/"+taskUUID, nil)
		if err != nil {
			return "", err
		}
		var task v2Task
		if err := json.Unmarshal(data, &task); err != nil {
			return "", fmt.Errorf("parse task: %w", err)
		}
		switch strings.ToUpper(task.Status) {
		case "SUCCEEDED":
			for _, e := range task.EntityList {
				if strings.EqualFold(e.EntityType, entityType) {
					return e.UUID, nil
				}
			}
			return "", fmt.Errorf("task %s succeeded but no %s entity found", taskUUID, entityType)
		case "FAILED", "ABORTED":
			return "", fmt.Errorf("task %s %s: %s", taskUUID, task.Status, task.ErrorDetail)
		}
	}
	return "", fmt.Errorf("task %s timed out after 5 minutes", taskUUID)
}
