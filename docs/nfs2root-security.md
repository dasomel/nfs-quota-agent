# NFS2ROOT host security

See CVE-2026-99362 vendor advisory. Restrict TCP/2049 to trusted NFS networks, verify the distribution's fixed kernel package (do not rely on uname -r because of backports), and validate NFS client and quota reconciliation after patching. This project-level diagnostic does not patch the kernel.