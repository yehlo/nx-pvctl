# Contributing to nx-pvctl

Thank you for your interest in contributing. This document covers how to set up the development environment, the conventions used in the codebase, and the process for submitting changes.

> **A word on scope:** `nx-pvctl` is a tool for a fairly specific infrastructure niche (Nutanix CSI, block volumes, Kubernetes). If you are working on a related use case — NutanixFiles, a different CSI version, or a different topology — please open an issue first to discuss the approach before investing time in a large PR. The [Technical Deep Dive](docs/technical-deep-dive.md) covers the extension points.

---

## Table of Contents

- [Prerequisites](#prerequisites)
- [Building](#building)
- [Project Layout](#project-layout)
- [Code Conventions](#code-conventions)
- [Testing](#testing)
- [How to Add a Feature](#how-to-add-a-feature)
- [Submitting a PR](#submitting-a-pr)
- [Reporting Bugs](#reporting-bugs)

---

## Prerequisites

- **Go 1.22+**
- Access to a Kubernetes cluster with the Nutanix CSI driver installed (for integration testing)
- A kubeconfig pointing at that cluster

No other tools are strictly required. The project has no code generation steps, no Makefiles, and no pre-commit hooks.

---

## Building

```bash
git clone https://github.com/yehlo/nx-pvctl.git
cd nx-pvctl

# Build the binary
go build -o nx-pvctl .

# Verify all packages compile
go build ./...

# Run linter (if you have golangci-lint installed)
golangci-lint run
```

Dependency management uses standard Go modules (`go.mod` / `go.sum`). When adding a new dependency:

```bash
go get <module>@<version>
go mod tidy
```

Commit both `go.mod` and `go.sum`.

---

## Project Layout

```
nx-pvctl/
├── main.go                   Entry point only — calls cmd.Execute()
├── cmd/                      CLI command definitions (Cobra)
│   ├── root.go               Global flags; subcommand registration
│   ├── common.go             Helpers shared by all commands
│   ├── migrate.go
│   ├── convert.go
│   └── import.go
├── internal/
│   ├── k8s/                  Kubernetes API operations (PV, PVC, CSI config)
│   ├── nutanix/              Nutanix API client (PE via v2 REST, PC via v4 SDK)
│   ├── transform/            PV construction and volumeHandle encoding/decoding
│   └── workflow/             Shared execution pipeline used by all commands
└── docs/
    └── technical-deep-dive.md
```

The `internal/` tree enforces a strict dependency direction:

```
cmd → workflow → nutanix
cmd → workflow → k8s
cmd → workflow → transform
nutanix ← (no upstream imports)
```

`nutanix`, `k8s`, and `transform` packages are pure — they do not import each other. Only `workflow` and `cmd` assemble them together.

---

## Code Conventions

### General

- Follow standard Go formatting (`gofmt`). The CI will reject unformatted code.
- Error messages are lowercase, no trailing punctuation: `"get PV %q: %w"`, not `"Get PV %q: %W."`.
- Wrap errors at every boundary: `fmt.Errorf("context: %w", err)`.
- Do not use `log.Fatal` or `os.Exit` inside `internal/` packages — return errors to the caller.
- CLI output (progress messages) goes to `fmt.Printf` on stdout. Warnings go to `fmt.Fprintf(os.Stderr, ...)`. Errors surface through Cobra's normal error path.

### Adding a flag

All flags live in the command file that owns them (`migrate.go`, `convert.go`, `import.go`). Global flags (applying to all commands) go in `root.go`. Use `cobra.Command.Flags()` for local flags and `PersistentFlags()` for global ones.

```go
f := migrateCmd.Flags()
f.StringVar(&myVar, "my-flag", "default", "Description of the flag")
```

### Adding a new internal API call

Add the method to the `nutanix.Client` interface in `internal/nutanix/interface.go`, then implement it in both `pe_client.go` (v2 REST) and `pc_client.go` (v4 SDK or v2 fallback). If PE and PC have fundamentally different semantics, document this clearly in the interface comment.

### Nutanix API details

- PE operations use the Prism v2 REST API at `/PrismGateway/services/rest/v2.0/`.
- PC operations use the Nutanix v4 Go SDK (`volumes-go-client/v4` and `clustermgmt-go-client/v4`). Only fall back to v2 REST when an operation is not available in v4 (currently: `CloneVolumeGroup`).
- All Nutanix API calls that start a task must poll `GET /tasks/{uuid}` to completion before returning. Use `peClient.waitForTask()` or `pcClient.waitForV2Task()` as patterns.
- TLS verification is disabled (`InsecureSkipVerify: true`) — this is intentional for Nutanix environments with self-signed certificates.

---

## Testing

There are currently no automated unit tests. Contributions that add test coverage are very welcome, especially for the `internal/transform` package which has no external dependencies and is straightforward to test.

### Writing unit tests

The `transform` package is the best place to start — `ParseVolumeHandle`, `EncodePESuffix`, `BuildVolumeHandlePC/PE`, and `RebuildPV` are all pure functions with no I/O:

```go
// internal/transform/handle_test.go
func TestEncodePESuffix(t *testing.T) {
    suffix, err := EncodePESuffix("0006384e-e512-f373-5e8e-7cc2558da53c")
    if err != nil {
        t.Fatal(err)
    }
    // {"v":1,"e":["8da53c"]} base64url-encoded
    want := "eyJ2IjoxLCJlIjpbIjhkYTUzYyJdfQ"
    if suffix != want {
        t.Errorf("got %q, want %q", suffix, want)
    }
}
```

### Integration testing against a live cluster

For now, the recommended integration test is running `--dry-run` against a real PV and inspecting the output:

```bash
# Should print a valid PV YAML without making any changes
./nx-pvctl convert \
  --context <your-context> \
  --pv <your-pv-name> \
  --dry-run
```

If you have access to both a PE-mode and PC-mode cluster, test the full cross-mode migration path:

```bash
./nx-pvctl migrate \
  --source-context <pc-cluster> \
  --source-pv <pv-name> \
  --target-context <pe-cluster> \
  --dry-run
```

---

## How to Add a Feature

### 1. Open an issue first

For any non-trivial change — new command, new storage type, new API version — open a GitHub issue describing the problem and proposed approach. This avoids duplicate work and ensures the design fits the project direction.

### 2. Keep changes focused

Each PR should do one thing. If you are adding support for NutanixFiles volumes, do not also refactor the credential parsing in the same PR.

### 3. Follow the extension points

The [Technical Deep Dive](docs/technical-deep-dive.md) has a dedicated section on [Adding a New Use Case](docs/technical-deep-dive.md#10-adding-a-new-use-case). Read it before making structural changes.

### 4. Document new flags

All user-facing flags need:
- A clear description string in the `f.StringVar(...)` / `f.BoolVar(...)` call
- An entry in the README usage table
- An example in the command's `Example:` field if the flag enables non-obvious behaviour

### 5. Update the README and technical docs

If your change affects user-visible behaviour, update `README.md`. If it changes how the internals work, update `docs/technical-deep-dive.md`.

---

## Submitting a PR

1. Fork the repository and create a branch from `main`:
   ```bash
   git checkout -b feat/my-feature
   ```

2. Make your changes. Run `go build ./...` and `gofmt -l .` before committing.

3. Write a clear commit message:
   ```
   feat(transform): support NutanixFiles volumeHandle format

   Adds ParseFilesVolumeHandle and BuildVolumeHandleFiles to handle
   the NFS-based handle format used by the NutanixFiles CSI storage type.
   ```
   Use the prefixes: `feat`, `fix`, `refactor`, `docs`, `test`, `chore`.

4. Push and open a pull request. Fill in the template:
   - **What does this PR do?** (one paragraph)
   - **How was it tested?** (cluster details, PV examples, dry-run output)
   - **Are there known limitations or follow-up items?**

5. If the PR touches Nutanix API calls, include a dry-run output snippet showing the correct PV YAML is produced.

---

## Reporting Bugs

Open a GitHub issue with:

- The command you ran (redact credentials and UUIDs if needed)
- The full error output
- The Nutanix CSI version (`kubectl get deployment -n nutanix-system -o yaml | grep image`)
- Whether the cluster is in PC or PE mode
- The output of `kubectl get pv <name> -o yaml` for the affected PV (redact sensitive values)

If the bug involves incorrect PV generation, also include what the expected PV YAML should look like and why.
