# Security Policy

## Reporting a vulnerability

**Do not open a public issue for a security vulnerability.**

Report privately via [GitHub private vulnerability reporting](https://github.com/weftplane/weftplane-operator/security/advisories/new).

Please include: a description of the issue, steps to reproduce or a proof of concept, affected versions/commit, and any mitigation you are aware of.

## Expectations

- Acknowledgment within 5 business days.
- Coordinated disclosure: we will work with you on a fix and advisory before public disclosure.

## Scope notes

- The Operator never reads Kubernetes Secrets (`secrets: none`, design-operator.md §7.1); reports involving secret exfiltration paths are high priority.
- All artifact references are digest-pinned; mutable-tag resolution anywhere in the reconcile path is a vulnerability.
- GitHub Actions in this repo are pinned to full commit SHAs; changes unpinned or to looser permissions warrant scrutiny.
