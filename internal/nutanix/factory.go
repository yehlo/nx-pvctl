package nutanix

import (
	"fmt"

	"github.com/yehlo/nx-pvctl/internal/k8s"
)

// NewClient creates a Nutanix Client for PC mode.
// For PE mode use NewClientForPEUUID which handles multi-PE credential selection.
func NewClient(mode k8s.CSIMode, creds []*k8s.NutanixCredential) (Client, error) {
	if len(creds) == 0 {
		return nil, fmt.Errorf("no Nutanix credentials provided")
	}
	cred := creds[0]

	switch mode {
	case k8s.CSIModePC:
		return newPCClient(cred.Endpoint, cred.Port, cred.Username, cred.Password)
	default:
		return newPEClient(cred.Endpoint, cred.Port, cred.Username, cred.Password), nil
	}
}

// NewClientForPEUUID selects the correct PE credential and returns a peClient.
//
// Selection order:
//  1. If override is non-nil, use it directly — no probing.
//  2. If exactly one credential is provided, use it directly.
//  3. Otherwise probe each credential's endpoint via GET /cluster, match the
//     returned cluster UUID against peUUID, and use the matching one.
//
// If peUUID is empty and more than one credential exists the function returns
// an error directing the user to set --pe-credential-secret explicitly.
func NewClientForPEUUID(peUUID string, creds []*k8s.NutanixCredential, override *k8s.NutanixCredential) (Client, error) {
	if override != nil {
		fmt.Printf("  Using PE credential override: %s:%s\n", override.Endpoint, override.Port)
		return newPEClient(override.Endpoint, override.Port, override.Username, override.Password), nil
	}

	if len(creds) == 0 {
		return nil, fmt.Errorf("no PE credentials provided")
	}

	if len(creds) == 1 {
		c := creds[0]
		fmt.Printf("  Using PE credential (single secret): %s:%s\n", c.Endpoint, c.Port)
		return newPEClient(c.Endpoint, c.Port, c.Username, c.Password), nil
	}

	// Multiple credentials: probe each endpoint to find the one whose cluster
	// UUID matches peUUID.
	if peUUID == "" {
		return nil, fmt.Errorf(
			"multiple pe-secret-N credentials found but no PE cluster UUID is known; " +
				"use --pe-credential-secret to specify which secret to use",
		)
	}

	fmt.Printf("  Multiple PE credentials found (%d), probing each to match cluster UUID %s...\n", len(creds), peUUID)
	for _, cred := range creds {
		fmt.Printf("  Probing %s:%s... ", cred.Endpoint, cred.Port)
		probe := newPEClient(cred.Endpoint, cred.Port, cred.Username, cred.Password)
		cl, err := probe.GetCluster()
		if err != nil {
			fmt.Printf("unreachable (%v)\n", err)
			continue
		}
		if cl.UUID == peUUID {
			fmt.Printf("matched (%s)\n", cl.Name)
			return newPEClient(cred.Endpoint, cred.Port, cred.Username, cred.Password), nil
		}
		fmt.Printf("cluster UUID %s — no match\n", cl.UUID)
	}

	return nil, fmt.Errorf(
		"no pe-secret-N credential matches PE cluster UUID %s; "+
			"use --pe-credential-secret to specify the correct secret",
		peUUID,
	)
}
