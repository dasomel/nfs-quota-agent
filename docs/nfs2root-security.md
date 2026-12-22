# NFS2ROOT (CVE-2026-99362) host security preflight

## Scope

NFS2ROOT is an out-of-bounds write in the Linux in-kernel NFS server (nfsd), reachable without authentication through the NFSv4.1/4.2 `SEQUENCE` operation. It is not a flaw in the quota controller or in filesystem project quotas. This utility is read-only: it changes no NFS setting, service, kernel module, or firewall rule, and it does not patch the kernel.

## Build and run

Run it on the NFS server host itself:

    go build -o nfs-quota-security-check ./cmd/nfs-quota-security-check
    sudo ./nfs-quota-security-check
    sudo ./nfs-quota-security-check --json

It reads the kernel release, the module list, `/proc/fs/nfsd/versions`, and the TCP listener tables of PID 1's network namespace (`/proc/1/net/tcp` and `tcp6`). In a container, mount the host procfs read-only and point `--proc-root` at it.

nfsd state is kept per network namespace. The result covers only the namespace that the inspected `versions` file and PID 1 belong to; a kernel NFS server started inside another namespace, such as a pod's, is not detected.

## Reading the result

| Result | Meaning |
|---|---|
| `NFSV4_MINOR_ENABLED` (high) | NFSv4.1 or 4.2 is enabled in the nfsd configuration. It does not prove that a server is running, nor that the kernel is unpatched. |
| `NFSD_STATE_UNKNOWN`, `NFSD_MODULE_UNKNOWN`, `TCP2049_UNKNOWN`, `KERNEL_RELEASE_UNKNOWN` | The data was missing, unreadable, or not recognizable. Treat it as unverified, not as safe. |
| `TCP2049_LISTENING` (info) | Something listens on TCP/2049 locally. Whether it is reachable from outside is not established. |
| `NO_INDICATOR` (info) | Everything was read, neither minor version is enabled, and nothing listens on TCP/2049 in the inspected namespace. This is still not patch verification. |

The exit code does not reflect findings; read the output or the JSON.

## Operator response

1. Compare the installed kernel package with your distribution's advisory for CVE-2026-99362. Distributions backport fixes, so `uname -r` alone cannot establish patch status.
2. Until patched, restrict TCP/2049 to trusted client and storage networks with a firewall, ACL, or security group. Do not rely on client restrictions in `/etc/exports`: the CNA record states that the vulnerable operations run without the export access check.
3. If NFSv4.1/4.2 is not needed, consider disabling it through your distribution's supported procedure and check client compatibility first. Stop the NFS server where it is unused.
4. Install the vendor kernel update and reboot if the advisory requires it.
5. Run the diagnostic again, then test NFS clients, exports, quota reconciliation, and storage workloads.

The tool deliberately carries no list of vulnerable kernel versions, for the same backport reason.

## References

- [CVE record (kernel CNA)](https://cveawg.mitre.org/api/cve/CVE-2026-99362)
- [Red Hat security data](https://access.redhat.com/hydra/rest/securitydata/cve/CVE-2026-99362.json)
- [Debian security tracker](https://security-tracker.debian.org/tracker/CVE-2026-99362)
