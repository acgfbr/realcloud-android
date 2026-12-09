# Contributing

Thanks for helping! This project is the open-source core of the [Real Cloud](https://real.cloud) Android runtime.

## Before you start

- **Bugs:** open an issue with the phone model, Android version, `realagent version`, what you did and the log.
- **Features:** open an issue first so we can agree on the approach before you write code.
- **Security issues:** do not open an issue. Follow [SECURITY.md](SECURITY.md).

## Workflow

We use GitHub Flow: `main` is always releasable, every change comes through a pull request.

1. Fork and create a branch from `main`: `feat/short-name`, `fix/short-name` or `docs/short-name`.
2. Make the change with tests. Keep pull requests small and focused.
3. Run the checks:
   ```bash
   cd agent
   gofmt -l .        # must print nothing
   go vet ./...
   go test ./...
   ```
4. Commit with a [Conventional Commits](https://www.conventionalcommits.org) message in English, signed off (see DCO below):
   ```bash
   git commit -s -m "fix(mcp): retry the screen dump when the first read is empty"
   ```
5. Open the pull request against `main` and fill in the template. CI must be green and one maintainer must approve. We squash-merge.

## Developer Certificate of Origin (DCO)

Every commit must have a `Signed-off-by:` line (`git commit -s`). It certifies that you wrote the change or have the right to submit it under the project license, as described in the [DCO](https://developercertificate.org). No CLA is needed: contributions are licensed under the [Apache License 2.0](LICENSE), the same as the project.

## Testing on a real phone

Most changes can be tested with `go test`. For anything that touches the phone, also try it on a real device:

```bash
cd agent
go build -o realagent . && ./realagent mcp -stdio
```

Say in the pull request which phone and Android version you used.

## Releases

Versions follow [SemVer](https://semver.org) and are tagged `vX.Y.Z`. Each release lists its changes in [CHANGELOG.md](CHANGELOG.md), and GitHub Actions builds the binaries attached to the release.

## Conduct

By participating you agree to follow the [Code of Conduct](CODE_OF_CONDUCT.md).
