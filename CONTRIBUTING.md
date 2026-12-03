# Contributing to weftplane-operator

Thanks for your interest in contributing.

## License

By contributing, you agree that your contributions will be licensed under the Apache License 2.0 ([LICENSE](LICENSE)).

## Commit messages

Follow [Conventional Commits](https://www.conventionalcommits.org/):

```
<type>(<optional scope>)!: <description>
```

Types: `feat`, `fix`, `docs`, `chore`, `refactor`, `test`, `ci`, `build`, `perf`, `revert`. CI rejects subjects that do not match.

## DCO

All commits must be signed off (`git commit -s`) certifying the [Developer Certificate of Origin](https://developercertificate.org/):

```
Signed-off-by: Your Name <you@example.com>
```

## Development

1. Fork and branch from `main`.
2. `go build ./... && go vet ./... && go test ./...` must pass locally.
3. Open a pull request with a clear description of the change.

## Reporting issues

Use GitHub issues. For security vulnerabilities, follow [SECURITY.md](SECURITY.md) — do not open public issues.
