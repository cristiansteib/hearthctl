# Development

Building, testing, running unprivileged and releasing. Back to the [README](../README.md).

Conventions and rules (dependencies, frozen contracts, adding a controller) are in
[AGENTS.md](../AGENTS.md). The design spec is [DESIGN.md](DESIGN.md).

## Make targets

Requirements: Go (version in `go.mod`) and `make`.

```sh
make build        # bin/hearthctl for this host
make test         # go test -race ./...
make lint         # go vet + gofmt check
make release      # dist/: hearthctl_<ver>_linux_{amd64,arm64,armv7,armv6}.tar.gz + checksums.txt
make sign         # sign checksums.txt (needs HEARTHCTL_SIGNING_KEY)
make verify-release
make install      # build, then `sudo hearthctl install` on this host
make e2e          # full install/ddns/self-update test in a systemd Docker container
make clean
make help
```

## Run unprivileged

Point the paths into `./.dev/` (git-ignored):

```sh
export HEARTHCTL_CONFIG=$PWD/.dev/config.yaml
export HEARTHCTL_STATE_DIR=$PWD/.dev/state
export HEARTHCTL_SECRETS_DIR=$PWD/.dev/credentials
export HEARTHCTL_SOCKET=$PWD/.dev/hearthctl.sock
mkdir -p .dev/state .dev/credentials

./bin/hearthctl config init
./bin/hearthctl daemon          # terminal 1
./bin/hearthctl status          # terminal 2
```

Secrets are encrypted here too. Outside `/etc/hearthctl` there is no sealed key, so
the first use creates a plain development key next to the config
(`.dev/data.key`, 0400); delete it together with `.dev/credentials` to start over.

## End-to-end test

`make e2e` runs the full install, ddns and self-update flow in a systemd Docker
container. It points hearthctl at a fake GitHub and Cloudflare through hidden
env vars (`HEARTHCTL_UPDATE_API_BASE`, `HEARTHCTL_RELEASE_BASE`,
`HEARTHCTL_CLOUDFLARE_API_BASE`, `HEARTHCTL_UPDATE_STABILITY`). They work in e2e
builds only: release binaries ignore them unless linked with
`-X github.com/cristiansteib/hearthctl/internal/testhooks.enabled=1`, which
`test/e2e/run.sh` adds to the ldflags (unit tests honour them too).

## Releasing (maintainers)

Releases are automatic. Write commit messages as
[Conventional Commits](https://www.conventionalcommits.org). Until hearthctl declares a
stable version, every release is a patch (0.0.x): `fix:`, `feat:`, `perf:`, `refactor:`
and breaking changes (`feat!:` or a `BREAKING CHANGE:` footer) all bump the patch number,
and there is no backward compatibility between 0.0.x versions. `docs:`, `test:`, `ci:`,
`build:` and `chore:` commits never release. The rules live in `.releaserc.json`
(`releaseRules`); remove them when the first stable version ships.

When CI passes on `main`, `.github/workflows/release.yml` runs
[semantic-release](https://semantic-release.gitbook.io) (versions pinned by
`.github/release/package-lock.json`, installed with `npm ci`). It works out the next
version, then runs `make release`, `make sign` and `make verify-release`, and publishes
a `vX.Y.Z` tag and GitHub release with the archives, `checksums.txt` and
`checksums.txt.sig`. It pushes no commits. The signing key is the
`HEARTHCTL_SIGNING_KEY` secret of the `release` environment, which only `main` can use.

To build and sign a release by hand:
`make release VERSION=vX.Y.Z && HEARTHCTL_SIGNING_KEY=... make sign && make verify-release`.

How users verify a release: [Security](security.md#verifying-a-release-by-hand).

## Roadmap

- **backups**: the second controller. It will reuse the same reconcile loop, status,
  and events. It will also need broader host read access, so the daemon's capability
  and sandbox settings will be revisited then.

## Contributing

See [AGENTS.md](../AGENTS.md) for development conventions, including the rule against
adding dependencies without approval.
