# Security Policy

## Reporting a vulnerability

**Do not open a public issue for a security vulnerability.**

Report privately via [GitHub private vulnerability reporting](https://github.com/weftplane/weftplane-operator/security/advisories/new).

Please include: a description of the issue, steps to reproduce or a proof of concept, affected versions/commit, and any mitigation you are aware of.

## Expectations

- Acknowledgment within 5 business days.
- Coordinated disclosure: we will work with you on a fix and advisory before public disclosure.

## Scope notes

- The Operator reads no user Kubernetes Secrets by default (`secrets: none`, design-operator.md §7.1). Two sanctioned, scoped exceptions exist: with `sandbox.enabled` the sandbox controller reads and copies run-scoped `wp-sbx-*` Secrets into sandbox namespaces; with `gatewayLease.enabled` the lease loop has write-only `create/update/patch` access to per-release `wp-gw-lease-*` Secrets and never reads them back. The chart mounts only infrastructure TLS material (webhook serving cert, registry CA, operator SPIFFE identity, Gateway internal CA) read-only. Reports involving secret exfiltration paths are high priority.
- All artifact references are digest-pinned; mutable-tag resolution anywhere in the reconcile path is a vulnerability.
- GitHub Actions in this repo are pinned to full commit SHAs; changes unpinned or to looser permissions warrant scrutiny.
