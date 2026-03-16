package cmd

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

var (
	kubeconfig           string
	peCredentialSecret   string
	peCredentialSecretNS string
	driverName           string
)

var rootCmd = &cobra.Command{
	Use:   "nx-pvctl",
	Short: "Nutanix CSI PersistentVolume migration and import tool",
	Long: `nx-pvctl helps Kubernetes operators migrate, convert, and import
Nutanix CSI-backed PersistentVolumes without copying underlying data.

It supports both Prism Element (PE) and Prism Central (PC) CSI deployment modes
and can convert PVs between modes or migrate them across clusters.`,
}

// Execute runs the root command.
func Execute() {
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func init() {
	rootCmd.PersistentFlags().StringVar(&kubeconfig, "kubeconfig", defaultKubeconfig(), "Path to kubeconfig file")
	rootCmd.PersistentFlags().StringVar(&peCredentialSecret, "pe-credential-secret", "", "Name of the Kubernetes secret holding PE credentials (skips auto-probe in multi-PE setups)")
	rootCmd.PersistentFlags().StringVar(&peCredentialSecretNS, "pe-credential-secret-namespace", "nutanix-system", "Namespace of --pe-credential-secret")
	rootCmd.PersistentFlags().StringVar(&driverName, "driver-name", "csi.nutanix.com", "CSI driver name; only PVs provisioned by this driver are processed")
	rootCmd.AddCommand(migrateCmd)
	rootCmd.AddCommand(convertCmd)
	rootCmd.AddCommand(importCmd)
}

func defaultKubeconfig() string {
	if home := os.Getenv("HOME"); home != "" {
		return home + "/.kube/config"
	}
	return ""
}
