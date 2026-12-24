# Contributing to nfs-quota-agent

Welcome! Thank you for helping improve the NFS Quota Agent. Please follow these guidelines to make sure your contributions can be reviewed and integrated smoothly.

## Development Setup

The project uses **Go 1.27**; the Docker builder digest currently selects **1.27.5** (the 2026-12-04 security release). Release binaries use the workflow-selected Go toolchain, recorded separately in release provenance.

We use a `Makefile` to automate common development workflows. The primary make targets are:

- `make build`         - Builds the binary into the `bin/` directory.
- `make test`          - Runs all unit tests.
- `make bench`         - Runs `BenchmarkWatchPVsEventStorm` at 100–2,000 PVs, one iteration repeated three times; stubbed quota commands measure the controller pipeline, not kernel enforcement. CI runs one iteration per size as informational output.
- `make verify`        - Runs fmt-check, vet, unit tests, and CI governance self-tests.
- `make ci-selftest`   - Runs the CI governance script self-tests, including citation-checker tests.
- `make test-coverage` - Runs unit tests and generates an HTML coverage report.
- `make fmt`           - Formats code according to standards using `go fmt`.
- `make vet`           - Runs static analysis check via `go vet`.
- `make lint`          - Runs quality checks via `golangci-lint` (if installed).
- `make license`       - Regenerates `THIRD_PARTY_LICENSES.md` from `go.mod`/`go.sum` and fails if any dependency's license isn't in `hack/allowed-licenses.txt`.
- `make sbom`          - Generates an SBOM (SPDX + CycloneDX) for the Go dependency tree via `trivy` (if installed).
- `make generate`      - Regenerates deepcopy code and the CRD manifest for `internal/apis/quota/v1alpha1` via `controller-gen`.
- `make compat-matrix`  - Validates `hack/compatibility-matrix.json` (the machine-readable filesystem/architecture/Kubernetes-version support matrix, #5) has the required shape; depends on `make compat-matrix-validate`, which runs `hack/validate-compatibility-matrix.py` against `hack/compatibility-matrix.schema.json` (a JSON Schema draft 2020-12 document) to catch typo'd `status` values, unknown keys, and `verified` entries missing `evidence`.
- `make verify-release RELEASE_DIR=<dir>` - Offline-verifies a downloaded release bundle's binaries/chart/SBOM/compatibility matrix against `release-manifest.json`'s recorded sha256 digests (#16, #26). Defaults `RELEASE_DIR` to the current directory.

If a PR changes `go.mod` or `go.sum`, run `make license` and commit the regenerated `THIRD_PARTY_LICENSES.md` — CI fails the `License Check` job if it goes stale.

If a PR changes `internal/apis/quota/v1alpha1/types.go`, run `make generate` and commit the regenerated `zz_generated.deepcopy.go` and `charts/nfs-quota-agent/crds/quota.nfs.io_quotapolicies.yaml` — CI fails the `Generate Check` job if either goes stale. Never hand-edit either generated file; fix the kubebuilder markers in `types.go` and regenerate instead.

### Make target ↔ CI job mapping

Every job in [`.github/workflows/ci.yaml`](.github/workflows/ci.yaml) has a local equivalent you can run before pushing, except where noted:

| CI job | Local equivalent |
|---|---|
| `Test` | `make test-coverage` (includes `-race`); CI also runs the event-storm benchmark (`make bench` repeats it three times locally) |
| `Lint` | `make lint` (CI pins `golangci-lint` to the version in `ci.yaml`'s `version:` field — install the same version locally with `go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@<version>` to avoid false negatives/positives from a version drift) |
| `Build` | `make build-linux` (CI builds `linux/amd64` + `linux/arm64` only; `build-linux` additionally builds `linux/arm/v7`) |
| `License Check` | `make license` (regenerates `THIRD_PARTY_LICENSES.md` in place and checks every dependency's license against `hack/allowed-licenses.txt`; if the file changed, `git diff` shows what CI's separate staleness check would have failed on — commit the update) |
| `Generate Check` | `make generate`, then `git diff --exit-code` on `internal/apis/quota/v1alpha1/zz_generated.deepcopy.go` and `charts/nfs-quota-agent/crds/quota.nfs.io_quotapolicies.yaml` |
| `Helm Lint` | `make helm-lint`, then `helm template ./charts/nfs-quota-agent --set metrics.serviceMonitor.enabled=true --set metrics.prometheusRule.enabled=true --set podDisruptionBudget.enabled=true` for the same smoke-test coverage CI runs; also `make helm-rbac-check helm-auth-check helm-alerts-check helm-schema-test` and `make helm-rules-test` (skipped without `promtool`) |
| `Compatibility Matrix` | `make compat-matrix-validate` (full JSON Schema validation via `hack/validate-compatibility-matrix.py`) then `make compat-matrix` (shape-only check — every entry in `hack/compatibility-matrix.json` has a `status` and `evidence` field). Neither can verify the `status` values themselves are still true; keep them honest by hand when new evidence appears, same as `hack/allowed-licenses.txt`. |
| `Security Scan` | **No local make target yet, and `govulncheck` is not a `go tool` dependency of this module** (unlike `go-licenses`/`controller-gen`). CI runs `aquasecurity/trivy-action` (filesystem scan) and `golang/govulncheck-action`; reproduce manually with `trivy fs .` (if `trivy` is installed) and `go run golang.org/x/vuln/cmd/govulncheck@latest ./...`. Tracked as a gap in #16. |

## Testing Conventions

All unit tests must remain hermetic and should not depend on external infrastructure, system binaries, or local NFS mount configurations.
1. **Mocking External Commands**: Always stub system utility execution (like `xfs_quota`, `setquota`, or `df`) by providing a fake `CommandRunner` instance via `quota.SetCommandRunnerForTesting`. Ensure you invoke the returned restore function to prevent state leaks across tests:
   ```go
   restore := quota.SetCommandRunnerForTesting(fakeRunner)
   defer restore()
   ```
2. **Kubernetes API Calls**: Avoid using real API servers. Mock cluster operations using the standard `k8s.io/client-go/kubernetes/fake` client-set.

The event-storm test uses progress-based waiting with stall detection and an overall cap; avoid replacing it with a fixed completion deadline on loaded hosts.

### End-to-End Testing (Air-Gap & Real Filesystem Quota)

The automated air-gap workflow is defined in [`.github/workflows/e2e-airgap.yaml`](.github/workflows/e2e-airgap.yaml) and orchestrated by `scripts/e2e/run-airgap-e2e.sh`. Running this workflow locally requires Linux with root, docker, kind, helm, the selected filesystem tools (`xfsprogs`, `e2fsprogs`/quota tools, or `btrfs-progs`), and nfs-kernel-server. CI runs the XFS/ext4/btrfs matrix on `ubuntu-latest`:

```bash
sudo bash scripts/e2e/run-airgap-e2e.sh
```

`E2E_NFS_SERVER` selects `kernel` (default) or `ganesha`; other values fail
before host setup. The additional kind+xfs Ganesha CI job installs Ubuntu's
`nfs-ganesha` and `nfs-ganesha-vfs` packages before the air-gap marker and records
their versions with `dpkg-query`. It exports the same path with FSAL_VFS over
NFSv4, RW access and no root squash, masks the kernel NFS service, and requires
every TCP/2049 listener to execute `ganesha.nfsd` with no kernel nfsd threads.
The existing NFSv4 mount probe and all quota assertions remain mandatory.
Only kind+xfs has a Ganesha CI leg; other Ganesha combinations are unverified.

It exercises:

1. Stage A: Host loopback filesystem (XFS/ext4 with project quotas, or btrfs with qgroups enabled), exported via `nfs-kernel-server`.
2. Stage B: Kind cluster with `extraMounts` for the NFS export and node labeled `nfs-server=true`.
3. Stage C: Offline release bundle build, verification, and zero-egress Helm install from the bundle's OCI archive with `image.pullPolicy=Never` and digest pinning.
4. Stage D: Real quota enforcement via PV annotations, native filesystem reports, and an over-limit non-root NFS write. Root writes are also checked: ext4 permits the privileged bypass; XFS/btrfs enforce the limit.
5. Stage D2: Burst application latency (100 PVs by default, `E2E_LATENCY_PVS`), bind-vs-apply diagnosis, then a pre-bound watch-path burst with per-phase histogram deltas. Five native limits are checked and test resources cleaned before Stage E. Timings are informational; correctness and cleanup are gates.
6. Stage E: Quota preservation across Helm rolling upgrade, rollback, and uninstall.

## Commit Message Guidelines

We use **Conventional Commits** to categorize modifications and automatically generate release notes using `git-cliff`. 

Format commit messages as:
```
<type>(<scope>): <description>

[optional body]
```
Common types: `feat`, `fix`, `docs`, `style`, `refactor`, `perf`, `test`, `build`, `ci`, `chore`.

## Pull Request Flow

1. Create a branch from `main` (e.g. `feat/my-awesome-feature`).
2. Implement your changes, adding clear comments and unit tests.
3. Validate your changes locally by running code style checks:
   ```bash
   make verify
   ```
4. Push your branch and open a Pull Request (PR) against the `main` branch.
5. All CI checks must pass, and the code must be reviewed by maintainers before merging.

## Release Process

We automate our releases through GitHub Actions. Pushing a SemVer-compliant Git tag (e.g., `v1.2.3`) to the repository triggers the release workflow, which compiles release binaries, packages Helm charts, builds multi-arch container images, and generates a changelog entry using `git-cliff`.

Before creating that tag, run `make release-preflight TAG=v1.2.3`. It fails
unless `charts/nfs-quota-agent/Chart.yaml`'s `version` and `appVersion` both
match the normalized tag (`1.2.3`). Set those Chart values as part of the
maintainer's release-time version decision; the preflight only verifies them.

Every release publishes a `release-manifest.json` GitHub Release asset recording the source commit, workflow run, container image digest, and sha256 digests of the chart, binaries, SBOM, and `compatibility-matrix.json`. After downloading a release's assets into one directory, verify them offline against that manifest with:

```bash
make verify-release RELEASE_DIR=<download-dir>
```

This checks every file's digest against what the release pipeline actually produced; it does not verify the container image itself (that needs registry access — the command to run is printed if the manifest names an image digest). See `hack/verify-release.py` for the full logic.

Since schemaVersion 4 (#26), the manifest also carries a `provenance` object binding *build inputs*, not just outputs, and a v4+ manifest with a missing or incomplete `provenance` is treated as a hard FAIL by `hack/verify-release.py`, not a silent pass. It records: sha256 of `go.sum`/`go.mod`; `binaryGoVersion`, the Go toolchain that compiled the release binaries (`go version` in the release-binaries job, not the workflow's version input — deliberately not named `goVersion`, since it is a *different* toolchain from the one that compiles the container image's binary, `builderImage`'s own); `sourceCommit`/`sourceTreeHash`; and the builder/runtime base image repository+digest parsed from `Dockerfile`. Pass `--source <checkout-dir>` to `hack/verify-release.py` to independently verify `go.sum`/`go.mod` sha256, and (when `<checkout-dir>` is itself a git checkout) `sourceCommit`/`sourceTreeHash`, against that checkout at the release tag; without `--source`, or when it isn't a git checkout, those checks print SKIP rather than FAIL. Exercise the schema locally without waiting for a release with `make release-manifest-local`. **Reproducibility boundary, stated honestly**: `go.sum`/`go.mod` hashes and `sourceCommit`/`sourceTreeHash` are independently verified by this script when `--source` is given. `binaryGoVersion` and the builder/runtime base image digests are recorded and printed (`INFO (not verified):`) but **not independently verified** by `hack/verify-release.py` — it has no registry access to confirm a digest actually describes the image that was built. The `apk` package closure baked into the image is recorded (in the image's own `/licenses/os-packages-manifest.txt` and the release's Syft SBOM) but deliberately not pinned or cross-checked here — Alpine's live package index doesn't keep old versions around, so pinning the full closure broke within hours when tried (see the "apk packages are recorded, not pinned" decision record on #26).

For supply-chain network security, every release job runs under StepSecurity Harden Runner with an explicit egress allowlist. See `docs/release-egress-block.md` for the audit-to-block transition procedure and rollout status.

To monitor drift between builds without breaking CI on upstream patch releases (D5), CI's Image Build job compares the built image's package closure against `hack/os-packages-baseline.txt` using `scripts/ci/apk-closure-drift.py` and reports drift in the job summary. To refresh the baseline locally after reviewing changes:

```bash
make docker-build
cid=$(docker create ghcr.io/dasomel/nfs-quota-agent:latest)
docker cp "$cid:/licenses/os-packages-manifest.txt" hack/os-packages-baseline.txt
docker rm "$cid"
```

The readiness citation check rejects ranges that are entirely blank and references to unmerged PRs. Run `python3 scripts/ci/check-doc-citations.py docs/cncf-readiness-draft.md`; add `--since <git-rev>` for advisory drift warnings, then inspect cited content because valid line numbers alone do not prove relevance. Dependabot groups all `github/codeql-action` sub-actions so their versions advance together.

## Developer Certificate of Origin (DCO)

Contributors are expected to sign off each commit using the
[Developer Certificate of Origin (DCO)](https://developercertificate.org/). A
sign-off records that you have the right to submit the contribution under the
project's license. Add it when creating a commit:

```bash
git commit -s -m "feat: describe the change"
```

This appends a trailer to the commit message using the name/email from your
`git config user.name` / `user.email`:

```
Signed-off-by: Your Name <your.email@example.com>
```

The project is adopting this convention to strengthen contribution provenance
as part of the CNCF Sandbox-readiness work tracked in [#81](https://github.com/dasomel/nfs-quota-agent/issues/81). It complements the existing supply-chain checks in CI, including dependency review and license checks.

If a commit is missing a sign-off, amend the most recent commit:

```bash
git commit --amend -s
```

For multiple commits, add a sign-off to each commit in the range you are preparing:

```bash
git rebase --exec 'git commit --amend --no-edit -s' origin/main
```

For now, DCO sign-off is a documented manual expectation. This change does not
propose adding DCO-enforcement CI; that remains a separate follow-up decision.
