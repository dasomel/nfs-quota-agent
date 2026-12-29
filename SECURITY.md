# Security Policy

English | [한국어](SECURITY-ko.md)

## Supported Versions

| Version | Supported          |
| ------- | ------------------ |
| v0.x    | :white_check_mark: |

Use the latest release for security fixes. v0.5.1 (2026-11-09) was security-only: `golang.org/x/net` v0.62.0, Go container builder 1.27.3, and an Alpine base refresh. v0.6.0 (2026-11-13) selects Go builder 1.27.4 for stdlib CVE-2026-97054. v0.7.0 (2026-12-23) selects Go builder 1.27.5 and `golang.org/x/net` v0.64.0, stops orphan clean-up from removing the data of a live volume when the agent can identify it from the cluster's PVs (the limits are in `docs/feature-guide.md`), and lets the dashboard API require a bearer token. v0.7.1 (2026-12-28) keeps Go builder 1.27.5 and `golang.org/x/net` v0.64.0, refuses a quota for a PV whose path leaves the export or whose directory is above another volume's, and reads the history file as a stream so that an upgrade with history enabled does not need more than the chart's default memory limit. v0.7.2 (2026-12-29) keeps Go builder 1.27.5 and `golang.org/x/net` v0.64.0, looks at the data before it moves a directory that is under another project's limit, no longer applies another project's limit to a volume while its `QuotaPolicy` cannot be read, and refuses a size below the data only where a limit is in force (with the exceptions in `docs/integration-contract.md`), setting the limit otherwise. These builder versions describe the container image; release binaries record their own toolchain in provenance.

## Security Model & Privileges

`nfs-quota-agent` operates as a node-level daemon with privileges required to query directory usage (`xfs_quota` / `quotactl` / directory walk) and enforce quota allocations on mounted NFS storage volumes.

- Daemon endpoints must run behind mTLS or Kubernetes RBAC authentication.
- Quota manipulation requests must validate volume boundary isolation to prevent path traversal.
- Never log plaintext credentials or volume authentication keys.

## Reporting a Vulnerability

Please report security issues responsibly. Do NOT create public GitHub issues for security vulnerabilities.
Use GitHub Private Vulnerability Reporting or contact the maintainers directly. Acknowledgement will be provided within 48 hours.

Reference: [OpenForge Security Standard](https://github.com/dasomel/openforge/blob/main/docs/security.md)
