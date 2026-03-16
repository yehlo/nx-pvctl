package k8s

import (
	"context"
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	nutanixNamespace  = "nutanix-system"
	initConfigMapName = "ntnx-init-configmap"
	pcSecretName      = "ntnx-secret-pc"
	csiDriverName     = "csi.nutanix.com"
)

// CSIMode represents the Nutanix CSI deployment mode.
type CSIMode string

const (
	CSIModePC CSIMode = "PC"
	CSIModePE CSIMode = "PE"
)

// InitConfig holds the parsed ntnx-init-configmap values.
type InitConfig struct {
	UsePC                           bool
	UsePETopology                   bool
	KubernetesClusterDeploymentType string
}

// NutanixCredential holds parsed Nutanix API credentials from a secret's key field.
type NutanixCredential struct {
	Endpoint string
	Port     string
	Username string
	Password string
}

// ParseSecretKey parses the "key" field of a Nutanix CSI secret.
// Format: <endpoint>:<port>:<username>:<password>
// The password may contain colons, so we only split on the first 3.
func ParseSecretKey(raw string) (*NutanixCredential, error) {
	parts := strings.SplitN(raw, ":", 4)
	if len(parts) != 4 {
		return nil, fmt.Errorf("invalid secret key format: expected <endpoint>:<port>:<user>:<password>")
	}
	return &NutanixCredential{
		Endpoint: parts[0],
		Port:     parts[1],
		Username: parts[2],
		Password: parts[3],
	}, nil
}

// GetInitConfig reads the ntnx-init-configmap from the nutanix-system namespace.
func GetInitConfig(ctx context.Context, client kubernetes.Interface) (*InitConfig, error) {
	cm, err := client.CoreV1().ConfigMaps(nutanixNamespace).Get(ctx, initConfigMapName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get %s/%s: %w", nutanixNamespace, initConfigMapName, err)
	}
	cfg := &InitConfig{
		UsePC:                           cm.Data["usePC"] == "true",
		UsePETopology:                   cm.Data["usePETopology"] == "true",
		KubernetesClusterDeploymentType: cm.Data["kubernetesClusterDeploymentType"],
	}
	return cfg, nil
}

// GetMode returns whether the cluster is running in PC or PE CSI mode.
func GetMode(ctx context.Context, client kubernetes.Interface) (CSIMode, error) {
	cfg, err := GetInitConfig(ctx, client)
	if err != nil {
		return "", err
	}
	if cfg.UsePC {
		return CSIModePC, nil
	}
	return CSIModePE, nil
}

// GetPCCredential reads the ntnx-secret-pc secret and returns its credential.
func GetPCCredential(ctx context.Context, client kubernetes.Interface) (*NutanixCredential, error) {
	secret, err := client.CoreV1().Secrets(nutanixNamespace).Get(ctx, pcSecretName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get secret %s/%s: %w", nutanixNamespace, pcSecretName, err)
	}
	raw, ok := secret.Data["key"]
	if !ok {
		return nil, fmt.Errorf("secret %s/%s missing 'key' field", nutanixNamespace, pcSecretName)
	}
	return ParseSecretKey(string(raw))
}

// GetPECredentialFromSecret reads a single named secret and returns its parsed credential.
// If namespace is empty it defaults to the nutanix-system namespace.
func GetPECredentialFromSecret(ctx context.Context, client kubernetes.Interface, secretName, namespace string) (*NutanixCredential, error) {
	ns := namespace
	if ns == "" {
		ns = nutanixNamespace
	}
	secret, err := client.CoreV1().Secrets(ns).Get(ctx, secretName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get secret %s/%s: %w", ns, secretName, err)
	}
	raw, ok := secret.Data["key"]
	if !ok {
		return nil, fmt.Errorf("secret %s/%s missing 'key' field", ns, secretName)
	}
	return ParseSecretKey(string(raw))
}

// GetPECredentials reads all pe-secret-N secrets and returns their credentials.
func GetPECredentials(ctx context.Context, client kubernetes.Interface) ([]*NutanixCredential, error) {
	secrets, err := client.CoreV1().Secrets(nutanixNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list secrets in %s: %w", nutanixNamespace, err)
	}
	var creds []*NutanixCredential
	for _, s := range secrets.Items {
		if !strings.HasPrefix(s.Name, "pe-secret-") {
			continue
		}
		raw, ok := s.Data["key"]
		if !ok {
			continue
		}
		cred, err := ParseSecretKey(string(raw))
		if err != nil {
			return nil, fmt.Errorf("parse secret %s/%s: %w", nutanixNamespace, s.Name, err)
		}
		creds = append(creds, cred)
	}
	if len(creds) == 0 {
		return nil, fmt.Errorf("no pe-secret-N secrets found in %s", nutanixNamespace)
	}
	return creds, nil
}

// csiLeaseName is the name of the Nutanix CSI provisioner lease in the nutanix-system namespace.
// The driver name uses hyphens (dots replaced) as lease names cannot contain dots.
const csiLeaseName = "csi-nutanix-com"

// GetCSILease returns the current CSI provisioner identity string from the lease.
// The provisioner identity (stored in the lease holder) is the value used in
// storage.kubernetes.io/csiProvisionerIdentity volumeAttribute on PVs.
func GetCSILease(ctx context.Context, client kubernetes.Interface) (string, error) {
	// Try the well-known lease name first
	lease, err := client.CoordinationV1().Leases(nutanixNamespace).Get(ctx, csiLeaseName, metav1.GetOptions{})
	if err == nil && lease.Spec.HolderIdentity != nil && *lease.Spec.HolderIdentity != "" {
		return *lease.Spec.HolderIdentity, nil
	}

	// Fall back: scan all leases in the namespace for one related to the CSI driver
	leases, err := client.CoordinationV1().Leases(nutanixNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("list leases in %s: %w", nutanixNamespace, err)
	}
	csiDriverDash := strings.ReplaceAll(csiDriverName, ".", "-")
	for _, l := range leases.Items {
		if strings.Contains(l.Name, csiDriverDash) || strings.Contains(l.Name, csiDriverName) {
			if l.Spec.HolderIdentity != nil && *l.Spec.HolderIdentity != "" {
				return *l.Spec.HolderIdentity, nil
			}
		}
	}
	return "", fmt.Errorf("no CSI lease found for %s in namespace %s", csiDriverName, nutanixNamespace)
}

// GetKubeSystemUID returns the UID of the kube-system namespace (used as K8sClusterID in PE mode).
func GetKubeSystemUID(ctx context.Context, client kubernetes.Interface) (string, error) {
	ns, err := client.CoreV1().Namespaces().Get(ctx, "kube-system", metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("get kube-system namespace: %w", err)
	}
	return string(ns.UID), nil
}
