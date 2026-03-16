package transform

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
)

const volumeHandlePrefix = "NutanixVolumes-"

// VolumeHandle represents a parsed Nutanix CSI volumeHandle.
type VolumeHandle struct {
	VolumeGroupUUID string
	// PESuffix is the decoded PE cluster short ID present in PE mode handles.
	// Empty in PC mode.
	PESuffix string
}

// peHandleMeta is the JSON payload encoded in the PE volumeHandle suffix.
type peHandleMeta struct {
	V int      `json:"v"`
	E []string `json:"e"`
}

// ParseVolumeHandle decodes a CSI volumeHandle string.
// PC format: NutanixVolumes-<vg-uuid>
// PE format: NutanixVolumes-<vg-uuid>#<base64url({"v":1,"e":["<last6>"]})>
func ParseVolumeHandle(handle string) (*VolumeHandle, error) {
	if !strings.HasPrefix(handle, volumeHandlePrefix) {
		return nil, fmt.Errorf("volumeHandle %q does not start with %q", handle, volumeHandlePrefix)
	}
	rest := strings.TrimPrefix(handle, volumeHandlePrefix)
	parts := strings.SplitN(rest, "#", 2)
	vh := &VolumeHandle{VolumeGroupUUID: parts[0]}
	if len(parts) == 2 {
		decoded, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			return nil, fmt.Errorf("decode PE handle suffix: %w", err)
		}
		var meta peHandleMeta
		if err := json.Unmarshal(decoded, &meta); err != nil {
			return nil, fmt.Errorf("unmarshal PE handle meta: %w", err)
		}
		if len(meta.E) > 0 {
			vh.PESuffix = meta.E[0]
		}
	}
	return vh, nil
}

// EncodePESuffix encodes a PE cluster UUID into the base64url suffix used in PE volumeHandles.
// The suffix is the last 6 hex characters of the last UUID segment.
// e.g. "0006384e-e512-f373-5e8e-7cc2558da53c" → last segment "7cc2558da53c" → last 6 → "8da53c"
func EncodePESuffix(peClusterUUID string) (string, error) {
	// UUID format: xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx
	parts := strings.Split(peClusterUUID, "-")
	if len(parts) != 5 {
		return "", fmt.Errorf("invalid PE cluster UUID format: %q", peClusterUUID)
	}
	lastSeg := parts[4] // e.g. "7cc2558da53c" (12 chars)
	if len(lastSeg) < 6 {
		return "", fmt.Errorf("PE cluster UUID last segment too short: %q", lastSeg)
	}
	shortID := lastSeg[len(lastSeg)-6:]

	meta := peHandleMeta{V: 1, E: []string{shortID}}
	payload, err := json.Marshal(meta)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(payload), nil
}

// BuildVolumeHandlePC returns the PC-mode volumeHandle for a given VG UUID.
func BuildVolumeHandlePC(vgUUID string) string {
	return volumeHandlePrefix + vgUUID
}

// BuildVolumeHandlePE returns the PE-mode volumeHandle for a given VG UUID and PE cluster UUID.
func BuildVolumeHandlePE(vgUUID, peClusterUUID string) (string, error) {
	suffix, err := EncodePESuffix(peClusterUUID)
	if err != nil {
		return "", err
	}
	return volumeHandlePrefix + vgUUID + "#" + suffix, nil
}
