# Documentation

User documents. Links marked 한국어 have a Korean version.

## Getting started

- [README](../README.md) ([한국어](../README-ko.md)): quick start, installation, chart values, troubleshooting.
- [Adoption guide](ADOPTION-GUIDE.md): what counts as a first verified success.
- [Feature guide](feature-guide.md) ([한국어](feature-guide_ko.md)): the dashboard tabs and their features.
- [Web UI guide](web-ui.md) ([한국어](web-ui_ko.md)): enabling the dashboard and its authentication.

## Operating

- [Troubleshooting](troubleshooting.md) ([한국어](troubleshooting_ko.md)): cause, confirming command and fix for every status reason, alert and Event.
- [Integration contract](integration-contract.md): the PV annotations, failure reasons and compatibility that other tools can rely on.
- [HA and DR](ha-dr.md): active/standby gate and recovery boundaries.
- [QuotaPolicy design](quotapolicy-design.md): the `QuotaPolicy` resource, its selectors and precedence.
- [Implementation status](IMPLEMENTATION-STATUS.md): what is implemented today.

## Security

- [Security threat model](security.md): why the agent is privileged, and its RBAC.
- [Security policy](../SECURITY.md) ([한국어](../SECURITY-ko.md)): reporting a vulnerability.
- [NFS2ROOT host preflight](nfs2root-security.md) ([한국어](nfs2root-security-ko.md)): read-only check for CVE-2026-99362 on the NFS server.

## Design

- [Architecture](architecture.md): subsystems and the PV-to-quota sequence.
- [Dashboard design tokens](../DESIGN.md): colors and layout rules of the web UI.
- [Architecture decision records](adr/README.md).
- [CNCF readiness tracker](cncf-readiness-draft.md): verified and unsupported combinations, project status.

Maintainer notes and past assessments are in [internal/](internal/).
