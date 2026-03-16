# Security Policy

## Scope

nx-pvctl is a local CLI binary. It does not run as a server, expose any network ports, or operate as a platform component. Security concerns are therefore limited to:

- Credentials read from Kubernetes secrets (`nutanix-system` namespace) — these are never written to disk or logged by this tool
- Kubeconfig files passed via `--kubeconfig` — handled directly by `client-go` and never stored
- The Nutanix API calls made on the user's behalf using those credentials

## Reporting a Vulnerability

Since this tool does not run as a hosted service, most issues are best handled as **regular GitHub issues**. Please open one at:

**[https://github.com/yehlo/nx-pvctl/issues](https://github.com/yehlo/nx-pvctl/issues)**

If you believe you have found an issue that could compromise credentials, cause unintended data destruction on Nutanix storage, or allow privilege escalation within a Kubernetes cluster, please describe it in detail in the issue. There is no need to use a private disclosure channel for a local CLI tool of this nature.

Include the following where possible:

- Description of the potential issue
- Steps to reproduce
- Affected version (`nx-pvctl --version`)
- Used CSI Version
- What impact you believe it could have

## Recommendations for Users

- Run nx-pvctl with a kubeconfig scoped to the minimum required permissions (read PVs/PVCs, write PVs/PVCs, read secrets in `nutanix-system`)
- Always use `--dry-run` first and review the output before applying changes
- Treat the tool as you would any other `kubectl`-based administrative tool — do not run it in untrusted environments or pipelines without reviewing what it will do
