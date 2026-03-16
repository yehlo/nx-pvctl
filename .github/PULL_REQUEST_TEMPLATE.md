<!--
Thank you for contributing to nx-pvctl! Please fill out this template to help us review your changes.
-->

## Description
<!-- Provide a clear and concise description of your changes -->

**What does this PR do?**

**Why is this change needed?**

## Related Issues

- Related to / Closes #

## Type of Change
<!-- Check all that apply -->

- [ ] Bug fix (non-breaking change that fixes an issue)
- [ ] New feature (non-breaking change that adds functionality)
- [ ] Breaking change (causes existing behaviour to change)
- [ ] Documentation update
- [ ] Refactoring (no functional changes)
- [ ] CI/CD or build changes
- [ ] Dependency update

## PR Title Format

This project follows [Conventional Commits](https://www.conventionalcommits.org/):

```
<type>(<scope>): <description>

feat(convert): add --dry-run support for PE→PC conversion
fix(workflow): handle missing peClusterRef gracefully
docs(readme): update kubeconfig flag examples
chore(deps): bump k8s.io/client-go to v0.30.0
```

## Testing

- [ ] `go vet ./...` passes
- [ ] `go test ./...` passes
- [ ] Manually tested with `--dry-run` against a real cluster

**Commands run locally:**
```bash

```

## Checklist

- [ ] Self-review completed
- [ ] No secrets or credentials committed
- [ ] README / docs updated if user-facing behaviour changed
- [ ] PR title follows Conventional Commits format
- [ ] Input validation added where needed

## Additional Context
<!-- Add any other context, considerations, or notes for reviewers -->

**Reviewer Notes:**
<!-- Anything specific you want reviewers to focus on? -->

**Follow-up Work:**
<!-- Any planned follow-up PRs or related work? -->

