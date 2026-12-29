# Changelog

All notable changes to this project will be documented in this file.

## [0.7.2] - 2026-12-29

### Bug Fixes

- **quota:** Serialise mapping-file writers with flock by @dasomel
- **cli:** Give --nfs-server-path in the cleanup --help examples by @dasomel
- **quota:** Lock a dedicated file instead of the projects file by @dasomel
- **quota:** Close the gaps found in the mapping-file lock review by @dasomel
- **quota:** Do not recover a finished mapping file rewrite by @dasomel
- Surface mapping file errors instead of passing over them by @dasomel
- **quota:** Keep the rewrite backup usable and restore it before writing by @dasomel
- **quota:** Restore an unfinished rewrite by its marker, not by content by @dasomel
- **quota:** Refuse a removal without room for its backup and tighten recovery by @dasomel
- **quota:** Sync the state directory before an add and pass over one without fsync by @dasomel
- **quota:** Drop the sync callback and the flag that upset gosec by @dasomel
- **quota:** Say only what happens to the backup and the lock by @dasomel
- **cleanup:** Do not take a discounted PV as proof of the cluster by @dasomel
- **agent:** Say when a stale record stays, refuse non-UTF-8 values by @dasomel
- **cleanup:** Withdraw the non-Bound discount and name the way out instead by @dasomel
- **quota:** Call a settings record stale only when it exists by @dasomel
- **agent:** Keep usage event state through one sample without a limit by @dasomel
- **agent:** Quiet the history skip log and correct small report texts by @dasomel
- **status:** Say that exceeded counts from 100%, not above it by @dasomel
- **agent:** Measure a directory whose limit has no report row on any shrink by @dasomel
- **agent:** Apply a limit again when its mapping line is lost by @dasomel
- **agent:** Restore a lost mapping with the limit in force by @dasomel
- **agent:** Write back a lost mapping line without applying a limit by @dasomel
- **agent:** Wait for a held mapping lock once per sync, not per volume by @dasomel
- **agent:** Write a lost line only for a directory that carries the project by @dasomel
- **agent:** Approve a shrink only on the row of the directory's project by @dasomel
- **agent:** Warn once per kind of mapping trouble and keep the episode by @dasomel
- **agent:** Do not trust another project's row in a takeover by @dasomel
- **agent:** Measure a takeover within bounds and say when a larger size is safe by @dasomel
- **agent:** Withhold another project's limit while the policy is unknown by @dasomel
- **agent:** Check the directory's project also where the report shows no limit by @dasomel
- **agent:** Withhold another project's limit from a directory without an ID by @dasomel
- **agent:** Do not leave a directory without a project unlimited under an unknown policy by @dasomel
- **agent:** Keep the known limit for the shrink guard where another project's is dropped by @dasomel
- **agent:** Look at the data where the start-up usage exceeds the capacity of an untagged directory by @dasomel
- **quota:** Expect the XFS limit rounded up to filesystem blocks by @dasomel
- **agent:** Read the XFS block size only where an apply needs it by @dasomel
- **quota:** Stop rounding to blocks at MaxInt64 instead of wrapping by @dasomel
- **agent:** Report an overlapping path also while the block size is unreadable by @dasomel
- **agent:** Measure a limit the PV's entry does not hold, unless another Bound PV is on the directory by @dasomel
- **agent:** Do not restore a remembered limit on another project's directory by @dasomel
- **agent:** Measure a directory with another project's ID before moving it by @dasomel
- **agent:** Keep the larger limit for PVs that share a project name by @dasomel
- **agent:** Let a shared limit be lowered when only the smaller size stands in the way by @dasomel
- **agent:** Measure again a directory that was refused, whatever start-up knew by @dasomel
- **agent:** Let no known limit or new PV hide a refused measurement by @dasomel
- **agent:** Keep a living PV's limit also where usage or a refusal is suspicious by @dasomel
- **agent:** Let an ID given by hand overrule a walk that failed by @dasomel
- **agent:** Set the limit where the directory has none by @dasomel
- **quota:** Fail on a usage or btrfs limit that cannot be read by @dasomel
- **agent:** Judge start-up data by the directory it was in by @dasomel

### CI/CD

- **lint:** Exclude the taint twins of G204 and G304 where those are by @dasomel
- Bump step-security/harden-runner from 2.24.0 to 2.24.1 by @dependabot[bot]
- Bump golangci/golangci-lint-action from 9.3.0 to 10.0.0 by @dependabot[bot]
- Bump codecov/codecov-action from 7.1.1 to 7.2.0 by @dependabot[bot]
- Drop the coverage upload that never succeeds by @dasomel
- Fail the coverage summary when the tool fails by @dasomel

### Documentation

- Update CHANGELOG.md for v0.7.1 by @github-actions[bot]
- Describe the mapping-file lock by @dasomel
- Describe the lock file in the state directory by @dasomel
- Correct what happens after a mapping-lock timeout by @dasomel
- Describe the refused removal and the set-aside earlier backup by @dasomel
- Correct the unlocked-write cases and add upgrade notes for the state directory by @dasomel
- State the unsearchable parent and the limits without directory fsync by @dasomel
- **cli:** Tell to check the cluster before clearing a PV's annotation by @dasomel
- Say when a limit set again is not announced by @dasomel
- Describe the unknown-policy project check by @dasomel
- Describe what an unknown policy does to a directory without a project by @dasomel
- Correct when an unknown policy restores a limit and when the file needs repair by @dasomel
- Say how XFS rounds a limit by @dasomel
- Name the unreadable block size and correct the XFS rounding comments by @dasomel
- List the trace paths against the merged XFS rounding by @dasomel
- Describe when a limit that is not the PV's own is measured by @dasomel
- Tag only the directory by hand on ext4 by @dasomel
- Say when a size is refused over the data by @dasomel
- Say which directories keep the refusal at start-up by @dasomel
- Complete when a volume stays without a limit by @dasomel
- Correct the v0.7.2 upgrade notes by @dasomel

### Features

- **cleanup:** Use and check the settings the agent recorded by @dasomel

### Miscellaneous

- **agents:** Add the behavior trace for the finished rewrite fix by @dasomel
- **agents:** Update the behavior trace for the review fixes by @dasomel
- **agents:** Update the behavior trace for the pending marker by @dasomel
- **agents:** Add the behavior trace for the state directory follow-ups by @dasomel
- **agents:** Record the withdrawn D12 loosening in the trace by @dasomel
- **agents:** Record the reproduction in the usage event edges trace by @dasomel
- **research:** Backfill GitHub Actions evidence by @github-actions[bot]

### Refactoring

- **agent:** Remove usedOnDisk, which only a test used by @dasomel
- **quota:** Return the usage with a single project's hard limit by @dasomel

### Styling

- **quota:** Wrap a doc comment by @dasomel
- **agent:** Simplify the remembered-limit condition by @dasomel

### Testing

- **quota:** Cover the unlocked warning and the ENOSPC retry by @dasomel
- **e2e:** Check a capacity that is not a whole number of blocks by @dasomel
- **agent:** Expect a limit set again on XFS in the blocks the filesystem holds by @dasomel
- **agent:** Restart the agent where a limit is lifted later by @dasomel

## [0.7.1] - 2026-12-27

### Bug Fixes

- **ui:** Count every failed volume, survive hostile names, show the totals by @dasomel
- **ui,status:** Share one PV listing, warn on listing errors, sanitise output by @dasomel
- **agent,history:** Record deletions in the audit log and keep 30 days of history by @dasomel
- **agent,history:** Keep the 30-day sample at scale, record only real clean-ups by @dasomel
- **ui:** Correct the trend notice, tell a zero change from no data by @dasomel
- **cleanup:** Read the agent's mapping files and remove only its own projects by @dasomel
- **agent:** Measure a directory before refusing it on a stale snapshot by @dasomel
- **agent:** Do not reuse a measurement that no longer describes the directory by @dasomel
- **agent:** Keep the measured usage as evidence, bound walks per pass by @dasomel
- **agent:** Serve deferred measurements in arrival order by @dasomel
- **cleanup:** Refuse a run on an incomplete PV list, read the limit back by @dasomel
- **cleanup:** Never lift a leftover's limit, stop on a missing mapping file by @dasomel
- **agent:** Refuse PV paths that leave the export by @dasomel
- **agent:** Re-check the PV path before each apply, require a directory by @dasomel
- **agent:** Refuse a PV whose directory overlaps another volume's by @dasomel
- **agent:** Count every bound PV, list only before an apply by @dasomel
- **agent:** Keep every bound PV as a user of its path in takeover by @dasomel
- **agent:** Measure a directory before its first limit by @dasomel
- **agent:** Report a limit applied below the data a volume holds by @dasomel
- **agent:** Drop a start-up limit when its path stops being that volume's by @dasomel
- **agent:** Keep the start-up limit while another PV names the path by @dasomel
- **agent:** Measure the directory when an unowned limit has no report row by @dasomel
- **metrics:** Report an undecided enforcement check, pin alert hold times by @dasomel
- **metrics:** Label a directory only from a PV this agent manages, Bound first by @dasomel
- **metrics:** Publish a late sample, date it at the collection's start by @dasomel
- **chart:** An empty metricsAddr really turns the endpoint off by @dasomel
- **cli:** Keep audit JSON lines as stored, skip unreadable log lines, refuse stray arguments by @dasomel
- **cli:** Help <command>, empty enum values, and smaller review items by @dasomel
- **quota,doctor:** Refuse arguments that begin with a dash; doctor review items by @dasomel
- **ui:** Make orphan deletion in the dashboard safe and honest by @dasomel
- **ui:** Delete orphans in one request and report what really happened by @dasomel
- **ui:** Make listed orphan deletion safe against resends and older agents by @dasomel
- **ui:** Bound orphan deletion requests and report partial failures honestly by @dasomel
- **ui:** Report refused deletions honestly and bound repeated requests by @dasomel
- **ui:** Treat a busy decoder as unknown outcome and refuse non-UTF-8 bodies by @dasomel
- **ui:** Refuse orphan paths containing U+FFFD by @dasomel
- **ui:** Say that names with the replacement character cannot be deleted either by @dasomel
- **ui:** Report unreadable status and policy lists as errors by @dasomel
- **ui:** Keep the operator's place on refresh and show load errors per source by @dasomel
- **ui:** Give reloaded lists a total, stable order by @dasomel
- **ui:** Bound hung loads and keep restored state on the right row by @dasomel
- **ui:** Load in older browsers, free the delete run early, keep notices still by @dasomel
- **ui:** Make the dashboard usable by keyboard, screen reader and phone by @dasomel
- **ui:** Manage focus, make shortcuts optional and fix axe findings by @dasomel
- **ui:** Keep automatic focus off the delete button and close QA findings by @dasomel
- **ui:** Close review and QA findings on dashboard paging by @dasomel
- **ui:** Keep the used pager control on screen and close review findings by @dasomel
- Show a quota limit that could not be read as unknown by @dasomel
- Treat a quota report that only states an error as unknown limits by @dasomel
- Take the filesystem detection error from the caller by @dasomel
- Return failed policy reads as errors, not as no policy by @dasomel
- Say PV information is unknown when PVs cannot be listed by @dasomel
- Keep usage and limits current while PVs cannot be listed by @dasomel
- **ui:** Say that the refused request deleted nothing, not that nothing was deleted by @dasomel
- **ui:** Keep failed volumes counted while PVs cannot be listed by @dasomel
- **quota:** Run external tools in the C locale by @dasomel
- **quota:** Find an xfs_quota error in the middle of a row by @dasomel
- **status:** Read an empty report without enforcement as unknown limits by @dasomel
- **status:** Read limits recorded under another path as unknown by @dasomel
- **ui:** Ask the audit log for what the server allows by @dasomel
- **ui:** Keep failed volumes whole through a PV outage by @dasomel
- **status:** Do not list inside volumes to find directory rows by @dasomel
- **status:** Keep every ancestor of a volume a container by @dasomel
- **ui:** Honor q=0 after other Accept-Encoding parameters by @dasomel
- **ui:** Order tied namespace bars and translate audit limit options by @dasomel
- **cleanup:** Keep lines when a read-back does not say the limit by @dasomel
- **cleanup:** Skip paths that look like a PV's under another base by @dasomel
- **audit:** Record a removed leftover line as cleanup_leftover by @dasomel
- **ui:** Keep volumes without a limit together when sorting by @dasomel
- **ui:** Show an advisory quota policy as not enforced by @dasomel
- **cleanup:** Read ext4 limits by project ID, unused projects included by @dasomel
- **cleanup:** Do not read a repquota report cut off part-way as no limit by @dasomel
- **history:** Load the history file as a stream by @dasomel

### Documentation

- Update CHANGELOG.md for v0.7.0 by @github-actions[bot]
- One working quick start, corrected statements, upgrade and uninstall by @dasomel
- Make the uninstall clean-up safe and fill first-install gaps by @dasomel
- Drop a wrong claim about the cleanup command and guard the snippets by @dasomel
- **security:** State that overlapping PV paths are not detected by @dasomel
- **contract:** Say when a takeover and an unread snapshot apply and report by @dasomel
- **contract:** Say when a Released PV's limit still refuses a smaller one by @dasomel
- **chart:** Name probe timings among the refused spellings, the Service port without a target by @dasomel
- Troubleshooting guide by status reason, with a completeness test by @dasomel
- **troubleshooting:** Fix the mapping-conflict remedy, causes and checks by @dasomel
- **troubleshooting:** Unfinished mapping entries, and that the linked commands name the quick-start project by @dasomel
- **quota,doctor:** Correct the escape hatch in validateQuotaArg's comment, state the source test's reach by @dasomel
- **doctor:** Do not overstate what the other safety tests cover by @dasomel
- **ui:** Describe the loading line, run end and the 30 second limit by @dasomel
- Say what stays current during a PV listing outage by @dasomel
- Describe the NFSQuotaLimitsUnknown alert by @dasomel
- **trace:** State the outcome as committed by @dasomel
- Note that the quota tools run in the C locale by @dasomel
- Describe compressed answers, the paged namespace bars and the audit limit by @dasomel
- Add the behavior trace for the answer size change by @dasomel
- Describe the rows kept through a PV outage by @dasomel
- Add the behavior trace for the PV outage follow-ups by @dasomel
- Describe which directories are quota rows by @dasomel
- Add the behavior trace for the quotas answer build cost by @dasomel
- State the ancestor rule for quota rows and its cost by @dasomel
- Scope the one-row rule to two levels below the export by @dasomel
- Record the real-host run in the behavior trace by @dasomel
- Record the trace of the outage and compression follow-ups by @dasomel
- Record the trace of the test deflaking by @dasomel
- **cleanup:** Describe the new skip reason, read-back rule and audit reason by @dasomel
- Record the trace of the cleanup keeping more by @dasomel
- **web-ui:** Describe sorting on every table by @dasomel
- Record the trace of sorting every table by @dasomel
- **cleanup:** Describe the ext4 read-back by project ID by @dasomel
- Record the trace of the ext4 read-back by ID by @dasomel
- Name v0.7.1 as the current release by @dasomel
- **history:** Describe reading an old history file and the limit for v0.6.0/v0.7.0 by @dasomel
- Record the trace of loading history as a stream by @dasomel
- Complete the v0.7.1 upgrade notes by @dasomel
- Say precisely which overlapping volumes v0.7.1 refuses by @dasomel

### Features

- **ui:** Show why a volume failed and what needs attention first by @dasomel
- **ui:** Say when a trend covers less than the window asked for by @dasomel
- **metrics:** PV status and enforcement gauges, alerts for failed enforcement by @dasomel
- **metrics:** Pv, pvc and namespace labels on the usage series by @dasomel
- **metrics:** Sample usage in the background, emit near-limit and exceeded events by @dasomel
- **chart:** Validate values with a JSON schema by @dasomel
- **cli:** --format json for status, top and audit; reject unknown flag values by @dasomel
- **cli:** Read-only doctor subcommand that checks a host and its configuration by @dasomel
- **ui:** Paginate long lists in the dashboard by @dasomel
- **chart:** Alert when quota limits cannot be read by @dasomel
- **ui:** Page the namespace bars by @dasomel
- **ui:** Sort every dashboard table by value by @dasomel

### Miscellaneous

- **evals:** Record the reproduction and fix in the troubleshooting-guide trace by @dasomel
- **evals:** Say when the mapping conflict was measured by @dasomel
- Annotate the directory reads the linter flags by @dasomel

### Performance

- **ui:** Compress API answers by @dasomel

### Testing

- **agent:** Wait for the reconcile counter before asserting it by @dasomel
- **ui:** Keep megabyte removal errors out of the test log by @dasomel
- Dereference the saturated total in the failure message by @dasomel
- **ui:** Add a benchmark for profiling the quotas answer by @dasomel
- **ui:** Size the quotas answer benchmark from the environment by @dasomel
- **status:** Cover the projects file in the ancestor rule by @dasomel
- **ui:** Pin what carried rows show during a PV outage by @dasomel
- **ui:** Measure what a waiting request keeps directly by @dasomel
- **ui:** Give the log package its output back after log tests by @dasomel
- **cmd:** Give the CLI helper room and name a timeout by @dasomel
- **ui:** Count what the whole handler keeps for a waiting request by @dasomel

## [0.7.0] - 2026-12-23

### Documentation

- Update CHANGELOG.md for v0.7.0-rc1 by @github-actions[bot]
- **security:** State the limit of the orphan clean-up fix by @dasomel

## [0.7.0-rc1] - 2026-12-23

### Bug Fixes

- **e2e:** Address critic findings on the restart-recovery stage by @dasomel
- **e2e:** Give the D4 writer pod time to terminate by @dasomel
- **ui:** Make Clean Up honour dry-run, cleanup switch and grace period by @dasomel
- **status:** Print EXCEEDED for directories at or over their quota by @dasomel
- **security:** Clear gosec G304 and bump golang.org/x/net to v0.64.0 by @dasomel
- **docker:** Move the Go builder to 1.27.5 by @dasomel
- **docker:** Keep the Go 1.27.5 builder on Alpine 3.24 by @dasomel
- **ui:** Refuse Delete Selected for orphans still in grace period by @dasomel
- **security-check:** Report unknown NFS and listener state as unknown by @dasomel
- **security-check:** Reject malformed rows and state the namespace limit by @dasomel
- **agent:** Never delete live PV data in orphan cleanup by @dasomel
- **agent:** Stop orphan cleanup when a PV cannot be located by @dasomel
- **agent:** Protect local and hostPath PVs from orphan cleanup by @dasomel
- **agent:** Treat a PV at or above the base path as covering it by @dasomel
- **agent:** Keep orphan cleanup away from lost+found by @dasomel
- **agent:** Skip lost+found at both scan levels and tighten Stage D5 by @dasomel
- **agent:** Do not report quotas as applied while they are not enforced by @dasomel
- **agent,chart:** Keep an unenforced agent running and scope its reports by @dasomel
- **agent:** Recheck the active marker under the lock and give the first sync time by @dasomel
- **agent,docs:** Write failures from stale PVs and correct the contract by @dasomel
- **agent:** Keep policy limits when QuotaPolicy cannot be read by @dasomel
- **agent:** Re-apply the live limit when a volume's policy is unknown by @dasomel
- **agent:** Do not read a missing project mapping as "no limit" by @dasomel
- **agent:** Let a new PV take over the path of a deleted volume by @dasomel
- **agent,quota:** Harden path takeover and orphan removal after review by @dasomel
- **agent:** Give a directory recreated during orphan removal its grace period by @dasomel
- **agent:** Apply a PV that takes over a path between two passes by @dasomel
- **ui:** Close the gaps found in review of the dashboard token by @dasomel
- **ui:** Bound the rejection log, answer refusals in JSON, repair the page by @dasomel
- **ui:** Check a dashboard token before keeping it by @dasomel

### Build

- Move the k8s.io module set to v0.37.4 and controller-tools to v0.23.0 by @claude

### CI/CD

- **e2e:** Add a k3s leg to the Air-Gap E2E by @dasomel
- **e2e:** Pull busybox before the k3s server starts by @dasomel
- **e2e:** Add an NFS-Ganesha leg to the Air-Gap E2E by @dasomel
- **e2e:** Allow Docker Hub's S3 blob host in the air-gap allowlists by @dasomel
- Bump sigstore/cosign-installer from 4.1.2 to 4.1.3 by @dependabot[bot]
- Bump actions/dependency-review-action from 5.0.0 to 5.0.1 by @dependabot[bot]
- Bump ossf/scorecard-action from 2.5.0 to 2.6.0 by @dependabot[bot]
- Bump step-security/harden-runner from 2.22.4 to 2.23.0 by @dependabot[bot]
- Bump azure/setup-helm from 5.0.1 to 5.1.0 by @dependabot[bot]
- **e2e:** Retry the docker restart after a start-limit hit by @dasomel
- Fold Dependabot action bumps (#266, #267, #268, #269, #272) by @claude
- **e2e:** Add a Kubernetes 1.37 Air-Gap E2E lane next to the 1.32 lane by @claude
- Bump the codeql-action group with 4 updates by @dependabot[bot]
- Bump softprops/action-gh-release from 3.0.5 to 3.0.6 by @dependabot[bot]
- Bump step-security/harden-runner from 2.23.0 to 2.24.0 by @dependabot[bot]
- Allow Docker Hub's S3 blob host in the image-build and release jobs by @dasomel
- Bump the OpenForge status publisher to 3bd88fa by @dasomel
- Pin the OpenForge status publisher to b6ef722 by @dasomel

### Documentation

- Update CHANGELOG.md for v0.6.0 by @github-actions[bot]
- **agents:** The btrfs path is verified end-to-end by the Air-Gap E2E by @dasomel
- Bring documentation up to date with v0.5.1 and v0.6.0 by @dasomel
- **evidence:** Record the restart-recovery run 43774470530 by @dasomel
- **evidence:** Record k3s E2E run 43851640987 and update readiness by @dasomel
- **evidence:** Record NFS-Ganesha E2E run 43877137487 and update readiness by @dasomel
- **readiness:** Follow the ganesha-provider.sh line range by @dasomel
- **agents:** Refresh agent instructions by @dasomel
- **evidence:** Record Stage D4 export-loss run 45483093957 by @dasomel
- **security:** Add NFS2ROOT operator guidance by @dasomel
- **security:** Add Korean NFS2ROOT host guidance by @dasomel
- **readme:** Sync prerequisites, hostPID and QuotaPolicy example with the code by @dasomel
- **cncf:** Add comparison table, quota-exceeded semantics and unsupported combinations by @dasomel
- State per-backend over-quota errors and unsupported combinations where users read by @dasomel
- Correct how project quota is enabled and checked by @dasomel
- Add the integration contract for platforms by @dasomel
- Record a hand check of CSI-provisioned volumes and NFSv3 (#270) by @dasomel
- Name the settings that the hand check shares with Narwhal by @dasomel
- Limit the Narwhal fit to builds after v0.6.0 and add the post-expansion check by @dasomel

### Features

- **cli:** Add read-only NFS host security preflight by @dasomel
- **agent:** Say why a PV's quota status is failed by @dasomel
- **ui:** Let the dashboard API require a bearer token by @dasomel

### Miscellaneous

- **evals:** Add trace for the restart-recovery stage by @dasomel
- **research:** Backfill GitHub Actions evidence by @github-actions[bot]
- **evals:** Add trace for the k3s E2E leg by @dasomel
- **evals:** Record the D4 cleanup timeout as reproduction and fix by @dasomel
- **agents:** Add operational trace for the status EXCEEDED fix by @dasomel
- **license:** Regenerate THIRD_PARTY_LICENSES for the x/ module bumps by @dasomel
- **agent-evals:** Record the compatibility-matrix fix in the upgrade trace by @claude
- **agent-evals:** Record the btrfs finding of Stage D7 by @dasomel

### Refactoring

- **e2e:** Dedupe the NFS server check and trim k3s/ganesha setup by @dasomel

### Styling

- **cmd:** Gofmt the NFS security checker by @dasomel

### Testing

- **e2e:** Kill the agent mid-burst and verify recovery (Stage D3) by @dasomel
- **e2e:** Add Stage D4 for NFS export loss and recovery by @dasomel
- **security:** Cover NFS host preflight findings by @dasomel
- **e2e:** Prove orphan cleanup and enforcement after agent replacement by @dasomel
- **e2e:** Turn enforcement off and on under a running agent by @dasomel
- **e2e:** Prove quotas on reused volume paths by @dasomel

## [0.6.0] - 2026-11-13

### Documentation

- Update CHANGELOG.md for v0.6.0-rc2 by @github-actions[bot]

## [0.6.0-rc2] - 2026-11-13

### Bug Fixes

- **release:** Accept a missing floating tag when verifying an RC by @dasomel

### Documentation

- Update CHANGELOG.md for v0.6.0-rc1 by @github-actions[bot]

### Miscellaneous

- **evals:** Add trace for the v0.6.0-rc2 release prep by @dasomel

## [0.6.0-rc1] - 2026-11-13

### Bug Fixes

- **e2e:** Parse kubectl dry-run output as a JSON stream in Stage D2 by @dasomel
- **e2e:** Treat any top-level items array as a list in Stage D2 parsing by @dasomel
- **e2e:** Harden burst diagnosis parsing after critic review by @dasomel
- **e2e:** Address critic findings on the pre-bound burst phase by @dasomel
- **agent:** Address critic findings on the reconcile phase timings by @dasomel

### Build

- Bump the Go builder to 1.27.4 (stdlib CVE-2026-97054) by @dasomel
- Keep the golang:1.27-alpine tag and pin its 1.27.4 digest by @dasomel

### CI/CD

- Bump the codeql-action group with 4 updates by @dependabot[bot]
- Bump softprops/action-gh-release from 3.0.3 to 3.0.4 by @dependabot[bot]
- Bump step-security/harden-runner from 2.22.3 to 2.22.4 by @dependabot[bot]
- Bump docker/login-action from 4.7.0 to 4.8.0 by @dependabot[bot]
- Bump ossf/scorecard-action from 2.4.4 to 2.5.0 by @dependabot[bot]
- **lint:** Extend the quota mapping-file G304 exclusion to mapping_cache.go by @dasomel
- **research:** Schedule weekly GitHub Actions evidence backfill by @dasomel
- **research:** Add operational trace for backfill workflow by @dasomel

### Documentation

- Update CHANGELOG.md for v0.5.1 by @github-actions[bot]
- **readiness:** Re-anchor the ext4 report citation after the mapping cache change by @dasomel
- **readiness:** Record real-filesystem quota application latency by @dasomel
- **dockerfile:** Replace stale builder provenance with the 1.27.4 digest's by @dasomel
- **evidence:** Record the pre-bound burst measurement from run 43152515457 by @dasomel
- **evidence:** Record per-phase reconcile timings from run 43249656424 by @dasomel

### Miscellaneous

- **evals:** Add trace for the E2E enforcement-latency stage by @dasomel
- **evals:** Add trace for the E2E burst diagnosis by @dasomel
- **evals:** Add trace for the kube API QPS flags by @dasomel
- **evals:** Add trace for the bind-vs-apply diagnosis by @dasomel
- **evals:** Add trace for the Go 1.27.4 bump by @dasomel
- **evals:** Add trace for the pre-bound burst phase by @dasomel
- **evals:** Add trace for the reconcile phase timings by @dasomel

### Performance

- **quota:** Cache parsed /etc/projects and /etc/projid mappings by @dasomel
- **quota:** Narrow XFS post-apply read-back to single project by @dasomel
- **agent:** Add --kube-api-qps/--kube-api-burst and raise the defaults to 50/100 by @dasomel
- **agent:** Record per-phase reconcile timings by @dasomel

### Testing

- **e2e:** Measure real-filesystem quota application latency (Stage D2) by @dasomel
- **e2e:** Add burst-rate diagnosis output to Stage D2 by @dasomel
- **e2e:** Record bind times in Stage D2 to locate the second burst serializer by @dasomel
- **e2e:** Measure the agent alone with pre-bound PVs in Stage D2 by @dasomel

## [0.5.1] - 2026-11-08

### Documentation

- Update CHANGELOG.md for v0.5.1-rc1 by @github-actions[bot]

## [0.5.1-rc1] - 2026-11-08

### Bug Fixes

- **ci:** Scope cancel-in-progress to pull_request events by @dasomel
- **research:** Record required CI operational trace by @dasomel
- **deps:** Bump golang.org/x/net to v0.60.0 (GO-2026-6603/6610/6611/6612/6617) by @dasomel
- **deps:** Bump golang.org/x/net to v0.62.0 (CVE-2026-97045, -78661) by @dasomel

### Build

- Bump alpine from `28bd5fe` to `294b683` by @dependabot[bot]
- Bump Go builder to 1.27.3-alpine (stdlib HIGH CVEs) by @dasomel

### CI/CD

- Add concurrency guards to prevent duplicate CI runs by @dasomel
- Bump OpenForge status publisher to revision-bound evidence by @dasomel
- Add operational trace for the OpenForge status publisher pin bump by @dasomel
- Bump github/codeql-action/upload-sarif from 4.38.0 to 4.38.2 by @dependabot[bot]
- Bump docker/setup-buildx-action from 4.3.0 to 4.4.1 by @dependabot[bot]
- Bump orhun/git-cliff-action from 4.9.0 to 4.9.1 by @dependabot[bot]
- Bump codeql-action init/autobuild/analyze to v4.38.2 together by @dasomel
- **e2e:** Pin Air-Gap E2E runner to ubuntu-24.04 by @dasomel
- **e2e:** Record that the 24.04 pin does not fix ext4 by @dasomel
- **e2e:** Load ext4 quota modules on linux-azure-7.0 kernels by @dasomel
- **e2e:** Tolerate a missing -extra package; drop the MS apt source by @dasomel
- Restore Lint and Trivy gates (golangci-lint v2.15.0, allow get.trivy.dev) by @dasomel
- Correct the trivy root-cause comments (pinned script, cache eviction) by @dasomel
- **e2e:** Run Air-Gap E2E on ubuntu-latest again (disable containerd image store) by @dasomel
- Bump all codeql-action sub-actions to v4.39.1 together; group them by @dasomel
- **citations:** Fail blank-line citations and add --since drift warning by @dasomel
- Bump docker/setup-qemu-action from 4.3.0 to 4.4.0 by @dependabot[bot]
- Bump anchore/sbom-action from 0.24.2 to 0.24.3 by @dependabot[bot]
- Bump actions/download-artifact from 8.0.1 to 8.0.2 by @dependabot[bot]
- Bump the codeql-action group with 4 updates by @dependabot[bot]
- Bump docker/login-action from 4.6.0 to 4.7.0 by @dependabot[bot]
- Bump step-security/harden-runner from 2.21.1 to 2.22.3 by @dependabot[bot]
- Bump actions/upload-artifact from 7.0.1 to 7.0.2 by @dependabot[bot]

### Documentation

- Update CHANGELOG.md for v0.5.0 by @github-actions[bot]
- **agent:** Add operational trace for concurrency-guard CI change by @dasomel
- **agent:** Point the codeql trio trace at its actual PR number by @dasomel
- **agent:** Correct stale facts and drop history narratives in AGENTS.md by @dasomel
- **readiness:** Refresh #81 evidence against 657d95f after v0.5.0 by @dasomel
- **readiness:** Correct the Cosign row's verify-published-digests citation by @dasomel
- **agents:** Prune restated global rules and fix stale references by @dasomel
- **agents:** Restructure agent instructions around AGENTS.md by @dasomel
- Repoint stale CLAUDE.md references to AGENTS.md by @dasomel
- Drop four-place wording in dependabot comment by @dasomel
- Repoint stale CLAUDE.md citations in comments by @dasomel
- **readiness:** Refresh #81 evidence against bfc4ab0 (2026-11-04) by @dasomel
- **readiness:** Cite source runs for the 2026-11-04 CI claims by @dasomel
- **readiness:** Record the #218/#220 fixes and remap e2e citations by @dasomel
- **readiness:** Note the x/net v0.62.0 bump in #220 by @dasomel
- **readiness:** Correct the Trivy root cause (cache eviction, pinned script) by @dasomel
- **readiness:** Write historical line moves as prose, not citations by @dasomel
- **readiness:** Record CI-measured PV scalability benchmark by @dasomel

### Miscellaneous

- Drop high-risk-path comment edits from this PR by @dasomel
- **agent:** Give the verification adapter a project-prefixed name by @dasomel
- **agent:** Restore historical evidence text and add operational trace for the adapter rename by @dasomel
- **research:** Add shared evidence recorder and CI validator by @dasomel
- **research:** Backfill measured GitHub Actions evidence by @dasomel
- **e2e:** Record the ubuntu-26.04 run in the trace by @dasomel
- **compat:** Record ext4, btrfs and linux/amd64 as verified; fix release job count by @dasomel
- **compat:** Cite the observed amd64 arch; per-job egress check in trace by @dasomel

### Testing

- **agent:** De-flake event-storm test; add 100-2000 PV scalability benchmark by @dasomel

## [0.5.0] - 2026-09-22

### Bug Fixes

- **chart:** Correct dashboard panel metric attribution and node label by @dasomel
- **quota:** Resolve name-keyed repquota -P rows for ext4 read-back verification (#149) by @dasomel
- **quota:** Reject repquota-sentinel project names and document projid mismatch hazard (#149) by @dasomel
- **e2e:** Run Stage D's primary writer non-root; document ext4's root quota bypass (#149) by @dasomel
- **e2e:** Fail closed when the root writer's exit code is missing; derive limits from ExpectedEnforcedBytes (#149) by @dasomel
- **e2e:** Treat "less than one write block remains" as at-hard-limit for ENOSPC (#149) by @dasomel
- **events:** Drop deprecated EventBroadcasterAdapter and fix E2E Event query (#152) by @dasomel
- **events:** Emit PolicyClamped only on mutation, size dedupe window above the sync tick, evict per-PV dedupe state (#152) by @dasomel
- **events:** Forget pruned/pathless PVs, dedup on message, cover real recorder RBAC by @dasomel
- **ci:** Never serve the runtime stage's apk upgrade from the BuildKit cache by @dasomel
- **agent:** Hydrate trace before evidence correlation by @dasomel
- **agent:** Record the replay date in UTC, not the author's local date by @dasomel
- **agent:** Parse skill front matter the way the auditor does by @dasomel
- **ci:** Keep the egress note four lines so doc citations do not move by @dasomel
- Harden file permissions and HTTP server timeouts flagged by gosec by @dasomel
- **ci:** Tolerate already-deleted refs in merged-branch cleanup by @dasomel
- **agent:** Keep change workflow outside skill registry by @dasomel
- **agent:** Avoid unverified portable skill registration by @dasomel

### Build

- **image:** Apk upgrade the runtime base packages so security fixes from the Alpine index reach the image (#150) by @dasomel
- Bump golang.org/x/time in the go-dependencies group by @dependabot[bot]

### CI/CD

- **security:** Scan the built image with Trivy and add the OpenSSF Scorecard workflow (#150) by @dasomel
- **scorecard:** Allow the Sigstore hosts the publish step signs results with (#150) by @dasomel
- **e2e:** Add ext4 and btrfs real-kernel quota enforcement to the Air-Gap E2E matrix (#149) by @dasomel
- **e2e:** Anchor the ext4 repquota project selector and keep ext4/btrfs matrix rows pending until CI proves them (#149) by @dasomel
- Retrigger workflows for c833020 (no Actions runs were created for the last two pushes) by @dasomel
- **e2e:** Use a decimal 100M PV capacity so the KB-flooring assertion is real (#149) by @dasomel
- **security:** Default workflows to a read-only token and bump x/mod for CVE-2026-56864/56865 by @dasomel
- Bump docker/setup-qemu-action from 4.2.0 to 4.3.0 by @dependabot[bot]
- Bump orhun/git-cliff-action from 4.8.0 to 4.9.0 by @dependabot[bot]
- Add OpenForge status publisher by @dasomel
- **agent:** Record status publisher trace by @dasomel
- **agent:** Align publisher trace with behavior gate by @dasomel
- **agent:** Canary OpenForge reusable gate by @dasomel
- Bump github/codeql-action/upload-sarif from 4.37.9 to 4.38.0 by @dependabot[bot]
- Add CodeQL analysis, gosec lint, and weekly E2E schedule by @dasomel
- Scope gosec exclusions per file and harden CodeQL egress by @dasomel
- Bump docker/build-push-action from 7.3.0 to 7.4.0 by @dependabot[bot]
- Bump codecov/codecov-action from 7.0.0 to 7.1.1 by @dependabot[bot]
- Bump github/codeql-action/analyze from 4.38.0 to 4.38.1 by @dependabot[bot]
- Bump github/codeql-action/autobuild from 4.38.0 to 4.38.1 by @dependabot[bot]
- Bump github/codeql-action/init from 4.38.0 to 4.38.1 by @dependabot[bot]

### Documentation

- Update CHANGELOG.md for v0.4.3 by @github-actions[bot]
- **adr:** Options and recommendation for Kubernetes Events and retry metrics (#152) by @dasomel
- **adr:** Fix reconcileResult citation and document C's namespace-default RBAC gap (#152) by @dasomel
- **adr:** Accept option D for Kubernetes Events and retry metrics per maintainer decision (#152) by @dasomel
- **readme:** Document the reserved nfs.io/project-name shapes rejected since #149 by @dasomel
- **skills:** Mirror the verification skill into .agents/skills for Codex and point it at AGENTS.md by @dasomel
- **security:** Define reduced OpenForge execution profile by @dasomel
- **agent:** Route Claude to canonical verification skill by @dasomel
- **agent:** Narrow verification skill activation by @dasomel
- **agent:** Make quota guidance task-relevant and risk-scoped by @dasomel
- Add research evidence collection guidance by @dasomel
- Catalog legacy evidence during development by @dasomel
- Refresh architecture views by @dasomel
- Audit and refresh project documentation by @dasomel
- **cncf:** Refresh the #81 readiness evidence against 60aa69a by @dasomel
- **cncf:** Refresh ci.yaml citations after #175 landed by @dasomel
- Document missing CLI flags and retire stale projectsFile gotcha by @dasomel
- Declare Beta project status in README by @dasomel
- **research:** Link AGENTS.md to the evidence standard, seed first batch by @dasomel
- **readiness:** Update retry_metrics.go citation range after array refactor by @dasomel
- **agent:** Document Claude adapter retention by @dasomel
- **agent:** Add risk-scaled change package workflow by @dasomel
- **change:** Add short-lived change package templates by @dasomel
- **agent:** Require risk-scaled change packages by @dasomel

### Features

- **chart:** Ship a Grafana dashboard and a metric-name lint for it (#151) by @dasomel
- **agent:** Emit events.k8s.io/v1 Events and retry metrics behind events.enabled (#152) by @dasomel
- **agent:** Add canonical nfs quota verification skill by @dasomel
- **agent:** Gate the verified skill claim on fresh-session evidence by @dasomel
- **chart:** Add opt-in NetworkPolicy template by @dasomel

### Miscellaneous

- **license:** Regenerate THIRD_PARTY_LICENSES.md after x/net and x/text bump by @dasomel
- **agent:** Require fresh replay before verified by @dasomel
- **agent:** Adopt OpenForge validation standards by @dasomel
- **ci:** Run the CI governance self-tests and add a verify entry point by @dasomel
- **ci:** Clean merged branches by @dasomel
- **ci:** Record branch cleanup behavior evidence by @dasomel
- **ci:** Bind typed branch-hygiene evidence by @dasomel
- **ci:** Sweep safely proven merged branches by @dasomel
- Regenerate THIRD_PARTY_LICENSES.md for dependency update by @github-actions[bot]
- **agent:** Record cleanup-branch fix as a bug-fix trace by @dasomel
- **agent:** Fix duplicate trace event id by @dasomel

### Refactoring

- **agent:** Turn legacy verification skill into adapter by @dasomel
- Consolidate duplicated parsing, dedup and histogram code since v0.4.3 by @dasomel
- **agent,events:** Apply deferred review findings; emit rejection Events at the guard sites by @dasomel

### Testing

- **agent:** Add operational trace for the events/retry-metrics change (#152) by @dasomel
- **agent:** Bind reusable gate rollout evidence by @dasomel
- **agent:** Add skill canonicalization trace by @dasomel
- **agent:** Record maturity evidence alignment by @dasomel

## [0.4.3] - 2026-09-04

### Documentation

- Update CHANGELOG.md for v0.4.3-rc2 by @github-actions[bot]

### Release

- **chart:** Align Chart.yaml version and appVersion to 0.4.3 for the stable release by @dasomel

## [0.4.3-rc2] - 2026-09-04

### Bug Fixes

- **ci:** Hash the raw index in the docker fallback of verify-published-digests instead of piping into an early-exiting awk (#5) by @dasomel

### Documentation

- Update CHANGELOG.md for v0.4.3-rc1 by @github-actions[bot]

### Release

- **chart:** Align Chart.yaml version and appVersion to 0.4.3-rc2 for the second rc verification tag by @dasomel

## [0.4.3-rc1] - 2026-09-04

### Bug Fixes

- **e2e:** Drop fsid=0 pseudo-root export breaking the NFSv4 wire path (#5) by @dasomel

### CI/CD

- **e2e:** Route the Stage D writer through the NFS wire path (#5) by @dasomel
- **release:** Verify published image digests against release manifest by @dasomel
- **release:** Classify rc tags by the pipeline's -rc rule and document post-publish failure handling (#5) by @dasomel

### Documentation

- Update CHANGELOG.md for v0.4.2 by @github-actions[bot]
- **adr:** Record QuotaPolicy admission options by @dasomel
- **adr:** Tighten webhook failure and trust boundaries by @dasomel
- **adr:** Name the bind-to-ensureQuota window as a limit of reconcile-time clamping (#132) by @dasomel
- **adr:** Accept option A (no admission webhook) per maintainer decision (#132) by @dasomel
- **readiness:** Refresh #81 evidence for v0.4.2, closed #26 and merged E2E (#81) by @dasomel
- **readiness:** Fix Cosign citation, false E2E trigger claim, and pasted-not-paraphrased run record (#81) by @dasomel
- **readiness:** Record real-NFS E2E evidence ahead of PR #142 merge (#81) by @dasomel
- **readiness:** Cite merged PR #142 for the NFS wire path E2E (#81) by @dasomel

### Testing

- **e2e:** Add behavior-contract trace for the NFS wire path fix (#5) by @dasomel

### Release

- **chart:** Align Chart.yaml version and appVersion to 0.4.3-rc1 for the rc verification tag by @dasomel

## [0.4.2] - 2026-09-03

### Documentation

- Update CHANGELOG.md for v0.4.2-rc1 by @github-actions[bot]
- **release:** Record that all release jobs run in egress block mode, verified on v0.4.1 and v0.4.2-rc1 (#26) by @dasomel

### Release

- **chart:** Align Chart.yaml version and appVersion to 0.4.2 for the stable release by @dasomel

## [0.4.2-rc1] - 2026-09-03

### CI/CD

- **release:** Block egress for the publishing and signing jobs using v0.4.1 audit evidence (#26) by @dasomel
- **release:** Keep rc tags off latest and mark rc releases as pre-release (#26) by @dasomel

### Documentation

- Update CHANGELOG.md for v0.4.1 by @github-actions[bot]
- **release:** Document Phase 3 egress block and rc verification policy (#26) by @dasomel
- **release:** Document the suffix-match wildcard exceptions as an accepted decision (#26) by @dasomel

### Release

- **chart:** Align Chart.yaml version and appVersion to 0.4.2-rc1 for the rc verification tag by @dasomel

## [0.4.1] - 2026-09-03

### Bug Fixes

- **release:** Log cosign in to GHCR before signing the Helm chart OCI artifact (#26) by @dasomel

### CI/CD

- **release:** Block egress for the read-only release jobs using v0.4.0 audit evidence (#26) by @dasomel

### Documentation

- Update CHANGELOG.md for v0.4.0 by @github-actions[bot]
- **release:** Document Phase 1 egress block rationale and add audit trace (#26) by @dasomel

### Release

- **chart:** Align Chart.yaml version and appVersion to 0.4.1 for the v0.4.1 tag by @dasomel

## [0.4.0] - 2026-09-03

### Bug Fixes

- **ci:** Modernize golangci-lint for Go 1.26 by @dasomel
- **lint:** Resolve golangci-lint v2 findings and add lint configuration by @dasomel
- **cleanup:** Make orphan detection CSI-aware and fail-closed by @dasomel
- **license:** Harden license tooling against silent failure, add GPL-2.0 written offer by @dasomel
- **chart:** Enforce single instance, drop anti-affinity and unused RBAC by @dasomel
- **agent:** Keep the applied-quota cache consistent with what is on disk by @dasomel
- **quota:** Fsync host project files and make a mid-rewrite crash recoverable by @dasomel
- **quota:** Reject conflicting and malformed project identities by @dasomel
- **lint:** Use ​ escape instead of a literal zero-width space (ST1018) by @dasomel
- **lint:** Drop unnecessary blank-identifier assignment (staticcheck S1005) by @dasomel
- **agent:** Remove --default-quota / --enforce-max-quota, dead since inception by @dasomel
- **docs:** Correct remaining references missed by the dead-flag removal by @dasomel
- **audit:** Log project ID allocation failures, not just apply failures by @dasomel
- **quota:** Reject a path claimed under a second project ID by @dasomel
- **agent:** Stop discarding orphan metadata-cleanup errors by @dasomel
- **quotapolicy:** Refuse a QuotaPolicy quota decrease below current usage by @dasomel
- **status:** Thread projectsFile/projidFile through GetDirUsages by @dasomel
- **agent:** Close shrink guard bypass on process restart by @dasomel
- **quota:** ValidateQuotaArg two more argv-bound paths an independent review caught by @dasomel
- **release:** Harden verify-release.py against a crafted manifest by @dasomel
- **quota:** ValidateQuotaArg the remaining unvalidated argv paths in the package by @dasomel
- **supply-chain:** Detect latest image tags correctly by @dasomel
- **agent:** Ignore unrelated historical traces by @dasomel
- **runtime:** Ship btrfs tooling required by backend by @dasomel
- **legal:** Correct btrfs-progs license to GPL-2.0-or-later by @dasomel
- **docs:** Point adoption guide to the doc that actually exists by @dasomel
- **ci:** Exempt dependabot action-pin-only bumps from the trace gate by @dasomel
- **agent:** Close three unsafe-shrink guard bypasses (#90) by @dasomel
- **ui:** Keyboard-operable expandable rows, alert role, invalid-end test by @dasomel
- **ui:** Require path on /api/history and add /api/history/stats (#96) by @dasomel
- **status:** Add allocated-size directory walk for the brownfield snapshot (#94) by @dasomel
- **agent:** Retry the brownfield prime until it succeeds and expose its state (#93) by @dasomel
- **agent:** Memoize usage-report absence per sync pass and rate-limit rejection logs (#92) by @dasomel
- **agent:** Keep shrink guard unprimed on mapping read failure by @dasomel
- **release:** Add --require-signatures to verify-release.py so skipped signatures fail (#26) by @dasomel
- **release:** Require every expected signature entry under --require-signatures (#26) by @dasomel
- **release:** Reject unsupported schema keywords in the compat-matrix validator (#5) by @dasomel
- **agents:** Use typed evidence prefixes in the gomod trace by @dasomel
- **dependabot:** Address security review findings on license regen workflow by @dasomel
- **dependabot:** Allow artifact-service egress and observe it on this PR by @dasomel
- **audit:** Address review findings on correlation/enforced-bytes PR by @dasomel
- **ci:** Require Dockerfile repository match in dependabot pin-only exemption by @dasomel
- **release:** Address independent review CRITICALs on offline bundle (#5) by @dasomel
- **release:** Address Codex critic + opus findings on offline bundle (#5) by @dasomel
- **release:** Address Codex final verification on offline bundle (#5) by @dasomel
- **release:** Decision D on manifest auto-discovery visibility (#5) by @dasomel
- **release:** Fail closed on incomplete v4 provenance, verify source commit/tree by @dasomel
- **release:** Reject concatenated JSON documents in provenance-meta.json by @dasomel
- **release:** Use CI-recognized evidence-reference prefixes in the Go 1.27 trace by @dasomel
- **quotapolicy:** Report LimitRange minimum conflicts in the LimitRangeConflict condition (#14) by @dasomel
- **quotapolicy:** Aggregate every LimitRange for conflict detection and state the real effect (#14) by @dasomel
- **quotapolicy:** Finish StorageClass binding review items (#14) by @dasomel
- **agent:** Refresh policy decision annotations on cache hits and harden the status signature (#14) by @dasomel
- **agent:** Record policy decisions only after the PV status write succeeds (#14) by @dasomel

### Build

- **docker:** Pin base images to digests, add dependabot docker ecosystem by @dasomel
- Bump alpine from 3.21 to 3.24 by @dependabot[bot]
- Bump golang from 1.26-alpine to 1.27-alpine by @dependabot[bot]
- **docker:** Align builder to Go 1.26 and pin apk packages (#26) by @dasomel
- **docker:** Pin the full apk closure in both Dockerfile stages (#26) by @dasomel
- **docker:** Refresh stale builder pcre2 pin by @dasomel
- **docker:** Record the apk closure instead of pinning it (#26) by @dasomel
- **docker:** Cross-compile natively instead of emulating the Go toolchain (#26) by @dasomel
- Bump golang from `b6890e3` to `ce864e7` by @dependabot[bot]
- **deps:** Bump the k8s.io module set to v0.36.4 and resolve the genproto split by @dasomel
- **go:** Move the toolchain to Go 1.27 everywhere it is pinned (supersedes #112) by @dasomel

### CI/CD

- Pin GitHub Actions to commit SHAs, add dependabot for action updates by @dasomel
- Bump docker/build-push-action from 6.19.2 to 7.3.0 by @dependabot[bot]
- Bump actions/checkout from 4.4.0 to 7.0.1 by @dependabot[bot]
- Bump actions/setup-go from 5.6.0 to 7.0.0 by @dependabot[bot]
- Bump codecov/codecov-action from 4.6.0 to 7.0.0 by @dependabot[bot]
- Bump actions/upload-artifact from 4.6.2 to 7.0.1 by @dependabot[bot]
- **license:** Enforce an explicit dependency license allowlist by @dasomel
- Bump azure/setup-helm from 4.3.1 to 5.0.1 by @dependabot[bot]
- Bump softprops/action-gh-release from 2.6.2 to 3.0.2 by @dependabot[bot]
- Bump actions/download-artifact from 4.3.0 to 8.0.1 by @dependabot[bot]
- Bump github/codeql-action/upload-sarif from 3.37.8 to 4.37.8 by @dependabot[bot]
- Bump docker/login-action from 3.7.0 to 4.6.0 by @dependabot[bot]
- Bump docker/setup-buildx-action from 3.12.0 to 4.3.0 by @dependabot[bot]
- Bump aquasecurity/trivy-action from 0.35.0 to 0.36.0 by @dependabot[bot]
- Bump docker/metadata-action from 5.10.0 to 6.2.0 by @dependabot[bot]
- Bump docker/setup-qemu-action from 3.7.0 to 4.2.0 by @dependabot[bot]
- **security:** Egress auditing on every job, pin floating Helm version by @dasomel
- **release:** Publish chart as a release asset and a signed-source release manifest by @dasomel
- **agent:** Gate operational traces against trusted baseline by @dasomel
- **supply-chain:** Gate mutable release inputs by @dasomel
- **agent:** Require traces for high-risk quota-agent changes by @dasomel
- **agent:** Correlate high-risk changes with trace evidence by @dasomel
- **agent:** Bind live filesystem runtime evidence by @dasomel
- Bump anchore/sbom-action from 0.24.0 to 0.24.2 by @dependabot[bot]
- Bump github/codeql-action/upload-sarif from 4.37.8 to 4.37.9 by @dependabot[bot]
- **license:** Fail an egress-blocked license-URL lookup as such, not as stale (#95) by @dasomel
- **license:** Validate GO_LICENSES_ATTEMPTS and test each discovery signal alone by @dasomel
- **build:** Gate the Dockerfile build on every PR before release (#26) by @dasomel
- **build:** Pin QEMU image and allow Docker Hub CDN by @dasomel
- **build:** Pin the buildx buildkit image to a digest (#26) by @dasomel
- **security:** Add positive-control negative egress check (#26) by @dasomel
- **egress:** Retry the positive control, never the negative one by @dasomel
- **dependabot:** Enable gomod ecosystem with license regen automation by @dasomel
- Bump softprops/action-gh-release from 3.0.2 to 3.0.3 by @dependabot[bot]
- Bump actions/dependency-review-action from 4.9.0 to 5.0.0 by @dependabot[bot]
- Bump step-security/harden-runner from 2.21.0 to 2.21.1 by @dependabot[bot]
- **dependabot:** Ignore uncoordinated k8s/docker bumps, exempt Dockerfile pin-only PRs by @dasomel
- **release:** Declare per-job egress allowlists ahead of the audit→block flip (#26) by @dasomel
- **image:** Report apk closure drift against a committed baseline (#26 D5) by @dasomel
- **image:** Read the apk closure from the same buildx output the job publishes (#26) by @dasomel
- **release:** Guard chart metadata before publishing by @dasomel
- **release:** Pin and log skopeo candidate by @dasomel
- **release:** Record preflight guard evidence by @dasomel
- **docs:** Add script and tests to check doc citations by @dasomel
- **docs:** Gate readiness doc citations and record the trace (#81) by @dasomel

### Documentation

- Update CHANGELOG.md for v0.3.0 by @github-actions[bot]
- Add Rust adoption assessment by @dasomel
- Describe Rust adoption candidate by @dasomel
- Capture Rust adoption scope by @dasomel
- Add temporary backlog review note by @dasomel
- Remove temporary backlog review note by @dasomel
- Temporary by @dasomel
- Replace AGENT.md with CLAUDE.md and refresh agent context by @dasomel
- Trim CLAUDE.md to non-derivable gotchas, extract verification skill by @dasomel
- **api:** Design the QuotaPolicy custom resource and define its types by @dasomel
- **contributing:** Add make target <-> CI job mapping table by @dasomel
- **chart:** Document the DaemonSet PDB scale-subresource limitation (#4) by @dasomel
- **security:** Dependency incident-response procedure + explicit go mod verify (#26) by @dasomel
- **claude:** Refresh CLAUDE.md gotchas from this session's findings by @dasomel
- **readme:** Add QuotaPolicy usage examples by @dasomel
- Add cross-agent engineering contract by @dasomel
- Add current implementation status snapshot by @dasomel
- **agent:** Correlate maintenance trace with changed paths by @dasomel
- **agent:** Mark maintenance trace strict and verified by @dasomel
- **compat:** Record repaired btrfs runtime dependency by @dasomel
- **legal:** Cover btrfs runtime package and pinned Alpine base by @dasomel
- Add quota first-success journey by @dasomel
- **readme:** Fix broken Korean README link by @dasomel
- **governance:** Add GOVERNANCE.md, MAINTAINERS.md, and a DCO convention by @dasomel
- **claude-md:** Correct btrfs gotcha, add ext4 kernel-module gotcha by @dasomel
- Add CNCF Sandbox readiness draft (#81) by @dasomel
- **chart:** Clarify ha.activeFile must be the container-side path by @dasomel
- **governance:** Add CODEOWNERS and refresh CNCF readiness draft (#81) by @dasomel
- **quotapolicy:** Document deterministic precedence with ResourceQuota/LimitRange/StorageClass/resize (#14) by @dasomel
- **trace:** State the exact helm-template diff for #110 by @dasomel
- **agent:** State slog's actual rendering of an empty correlation_id by @dasomel
- **dependabot:** State that ignore also suppresses security PRs by @dasomel
- **dependabot:** State the real coordinated k8s bump procedure by @dasomel
- Refresh implementation status and operator success guidance (rebased from docs/adoption-refresh) by @dasomel
- **release:** Order the egress flip by blast radius and fix allowlist gaps (#26) by @dasomel
- **trace:** Record a reproducible deliberate-breakage for watch-path provenance (#14) by @dasomel
- **release:** Fix air-gap verification command by @dasomel
- **quotapolicy:** Document StorageClass selector safety (#14) by @dasomel
- **trace:** Record the passing air-gap E2E run (#5) by @dasomel
- **trace:** Record Opus review fixes and deliberate breakage verification (#14) by @dasomel
- **quotapolicy:** Document admission-time correlation ID as open (#14) by @dasomel
- **cncf:** Evidence-backed readiness status and periodic review checklist (#81) by @dasomel
- **cncf:** Replace nonexistent PR #4 citations and mark pending E2E rows (#81) by @dasomel
- **cncf:** Correct readiness evidence (#81) by @dasomel
- **cncf:** Fix readiness table lint (#81) by @dasomel
- **cncf:** Correct issue-number evidence (#81) by @dasomel
- **cncf:** Mark NFS E2E evidence pending (#81) by @dasomel
- **cncf:** Cite privilege analysis source (#81) by @dasomel
- **cncf:** Add vulnerability check install step (#81) by @dasomel
- **cncf:** Make every citation verifiable (#81) by @dasomel
- **cncf:** Sync counts after citation pass (#81) by @dasomel
- **cncf:** Relevance pass rows 1–15 (#81) by @dasomel
- **cncf:** Relevance pass rows 16–30 (#81) by @dasomel
- **cncf:** Relevance pass rows 31–45 (#81) by @dasomel
- **cncf:** Relevance pass rows 46–55 (#81) by @dasomel
- **cncf:** Relevance pass rows 56–63 (#81) by @dasomel
- **cncf:** Complete evidence relevance pass (#81) by @dasomel

### Features

- **production:** Real health semantics, probes, HA defaults, drop hostPID by @dasomel
- **chart:** Run as a DaemonSet, reject surge upgrades and empty nodeSelector by @dasomel
- **api:** Generate QuotaPolicy deepcopy and CRD, ship it in the chart by @dasomel
- **metrics:** Add a critical PrometheusRule alert for quota exhaustion by @dasomel
- **quotapolicy:** Reconcile QuotaPolicy CRD into filesystem quota enforcement by @dasomel
- **agent:** ResourceVersion-aware List-then-Watch for the PV watch loop by @dasomel
- **agent:** Per-PV reconcile work queue with bounded workers, metrics, drain by @dasomel
- **agent:** HA active/standby quota mutation gate by @dasomel
- **ui:** Read-only REST facade for QuotaPolicy (/api/quota-policies) by @dasomel
- **agent:** Expose enforced quota limit distinctly from requested capacity by @dasomel
- **release:** Add machine-readable filesystem/arch/k8s-version compatibility matrix by @dasomel
- **quota:** Read back and verify filesystem quota state after apply (#10) by @dasomel
- **quotapolicy:** Implement Drifted condition via independent read-back by @dasomel
- **release:** Offline-verify a downloaded release bundle against release-manifest.json by @dasomel
- **agent:** Adopt OpenForge behavior and trace evals by @dasomel
- **agent:** Align evaluator with canonical OpenForge schema by @dasomel
- **agent:** Align reference trace with canonical schema by @dasomel
- **agent:** Add incremental trace recorder by @dasomel
- **agent:** Add trusted baseline regression gate by @dasomel
- **agent:** Add trusted behavior baseline by @dasomel
- **supply-chain:** Add mutable input regression guard by @dasomel
- **agent:** Define nfs-quota-agent high-risk trace policy by @dasomel
- **agent:** Add risk-based trace requirement gate by @dasomel
- **agent:** Add trace evidence correlation gate by @dasomel
- **agent:** Enforce strict outcome evidence consistency by @dasomel
- **agent:** Require strict passed evidence for high-risk traces by @dasomel
- **agent:** Add live verification binder by @dasomel
- **api:** Register QuotaPolicy GroupVersion/SchemeBuilder (#13) by @dasomel
- **ui:** Declare OpenForge archetype and close design-system a11y gaps by @dasomel
- **ui:** Custom trends range, QuotaPolicy tab, HA standby badge, contrast fixes by @dasomel
- **release:** Add JSON Schema and validator for the compatibility matrix (#5) by @dasomel
- **chart:** Pin the agent image by digest for air-gap installs (#5) by @dasomel
- **audit:** Add correlation ID, enforced-bytes, and policy provenance by @dasomel
- **release:** Add offline air-gap install bundle (part of #5) by @dasomel
- **release:** Bind build-input provenance into release-manifest.json (schemaVersion 4) by @dasomel
- **agent:** Record QuotaPolicy provenance on watch-path audit entries (#14) by @dasomel
- **quotapolicy:** Add storageClassNames selector and regenerate CRD (#14) by @dasomel
- **quotapolicy:** Match PVs by StorageClass and fail closed on path fallback (#14) by @dasomel
- **agent:** Stable QuotaPolicy decision IDs on PV annotations and audit (#14) by @dasomel

### Miscellaneous

- Remove temporary CI note by @dasomel
- **license:** Generate third-party licenses, SBOM, and GPL compliance notices by @dasomel
- **license:** Regenerate third-party inventory after the controller-gen tool by @dasomel
- **chart:** Reconcile appVersion with the last actual release tag by @dasomel
- Retrigger CI after GitHub Actions outage by @dasomel
- Retrigger CI now that Actions is operational by @dasomel
- **openforge:** Standardize Korean documentation, adopt security policy, and add GitHub templates by @dasomel
- **agent:** Protect CI governance scripts as high risk by @dasomel
- **agents:** Add operational trace for the shrink-guard fix (#90) by @dasomel
- **agents:** Add operational trace for the OpenForge design-system PR (#97) by @dasomel
- **agents:** Add operational trace for the /api/history path fix (#96) by @dasomel
- **agents:** Add operational trace for the flaky reconcile-queue test fix (#103) by @dasomel
- **agents:** Add operational trace for the brownfield-guard follow-ups (#92 #93 #94) by @dasomel
- **agents:** Record the mapping-file and race fixes in the brownfield-guard trace (#92 #93 #94) by @dasomel
- **agents:** Add operational trace for verify-release strict mode (#26) by @dasomel
- **agents:** Add operational trace for the License Check egress fix (#95) by @dasomel
- **agents:** Add operational trace for the compat-matrix validator (#5) by @dasomel
- **agents:** Record the validation gap as a bug fix in the compat-matrix trace (#5) by @dasomel
- **agents:** Add operational trace for the toolchain/apk pin change (#26) by @dasomel
- **agents:** Fold the bug-fix triad into the toolchain/apk trace (#26) by @dasomel
- **agents:** Add real CI evidence for the negative-egress positive control by @dasomel
- **agents:** Record the exact CI run confirming the retry change by @dasomel
- **evals:** Trace StorageClass binding safeguards (#14) by @dasomel

### Refactoring

- **agent:** Dedup expectedEnforcedBytes into quota.ExpectedEnforcedBytes by @dasomel

### Testing

- **quota:** Add a native fuzz test for validateQuotaArg by @dasomel
- **quota:** Add fuzz coverage for the btrfs qgroup show output parser by @dasomel
- **agent:** Verify a Kubernetes API list failure never manufactures orphans by @dasomel
- **agent:** Verify a process restart converges drifted quota to desired state by @dasomel
- **quota:** Fuzz the xfs/ext4 quota report parsers by @dasomel
- **agent:** Add first operational pilot trace by @dasomel
- **agent:** Record mutable input guard maintenance trace by @dasomel
- **runtime:** Verify filesystem tools in shipped image by @dasomel
- **agent:** Add filesystem runtime regression trace by @dasomel
- **agent:** Make the delete-after-in-flight reconcile test condition-based (#103) by @dasomel
- **quotapolicy:** Cover StorageClass binding resolution and fallback rejection (#14) by @dasomel
- **e2e:** Air-gap install, quota enforcement, upgrade and rollback on XFS prjquota (#5) by @dasomel
- **e2e:** Pin kind by its published checksum and harden host setup (#5) by @dasomel
- **e2e:** Resolve kind docker bridge IPv4 gateway and export subnet (#5) by @dasomel
- **e2e:** Fix oci untar permissions, image tag reference, and quota assertions (#5) by @dasomel
- **e2e:** Match resolved project name in host xfs_quota report (#5) by @dasomel
- **e2e:** Capture writer diagnostics and accept ENOSPC at XFS quota limit (#5) by @dasomel
- **e2e:** Record successful air-gap quota run (#5) by @dasomel
- **e2e:** Bind quota proof to resolved project (#5) by @dasomel
- **e2e:** Pin loaded image digest when available (#5) by @dasomel
- **e2e:** Enforce zero egress during air-gap stages (#5) by @dasomel
- **e2e:** State hostpath coverage boundary (#5) by @dasomel
- **e2e:** Preload test images and scope the zero-egress assertion to the air-gap window (#5) by @dasomel
- **e2e:** Bind the quota proof to the directory's project id via lsattr (#5) by @dasomel
- **agent:** Verify policy decision cache-hit refresh, unchanged no-op, and nil attempt preservation (#14) by @dasomel

### Release

- **chart:** Align Chart.yaml version and appVersion to 0.4.0 for the v0.4.0 tag by @dasomel

### Security

- **ci:** Switch harden-runner from audit to block with per-job allowlist by @dasomel
- **ci:** Review dependency changes in pull requests by @dasomel
- **release:** Sign release artifacts with cosign, publish chart via OCI by @dasomel

## [0.3.0] - 2026-07-19

### Documentation

- Update CHANGELOG.md for v0.2.2 by @github-actions[bot]

### Features

- OSS modernization — Go 1.26, tests, btrfs, docs/Helm, UI overhaul (#2) by @dasomel

## [0.2.2] - 2026-03-23

### Bug Fixes

- Correct trivy-action version tag (no v prefix) by @dasomel
- Address all 16 code review issues by @dasomel
- **deps:** Upgrade vulnerable indirect dependencies by @dasomel
- **lint:** Remove unused save() method in history store by @dasomel
- **ci:** Update trivy-action to v0.35.0 by @dasomel
- **ci:** Upgrade Go 1.24 → 1.25 to fix stdlib CVEs by @dasomel
- **ci:** Use goinstall mode for golangci-lint to support Go 1.25 by @dasomel
- **ci:** Update trivy-action in release.yaml to v0.35.0 by @dasomel
- **docker:** Upgrade base image golang:1.24 → 1.25 by @dasomel

### Documentation

- Update CHANGELOG.md for v0.2.1 by @github-actions[bot]
- Update CHANGELOG.md for v0.2.2 by @github-actions[bot]

### Miscellaneous

- Add .bkit/ and .omc/ to .gitignore and untrack state files by @dasomel

### Refactoring

- Apply simplify cleanup across agent, history, quota packages by @dasomel

### Security

- V0.2.2 by @dasomel

## [0.2.1] - 2026-02-09

### Documentation

- Add feature guide with screenshots (EN/KO) by @dasomel

### Refactoring

- Reorganize into internal packages and clean up project by @dasomel

## [0.2.0] - 2026-02-08

### Bug Fixes

- Add required volume mounts for xfs_quota operation by @dasomel
- Add CSI NFS PV support for quota sync by @dasomel
- Fix Web UI quota display by parsing /etc/projid and /etc/projects by @dasomel
- Handle long LVM device names in filesystem detection by @dasomel
- Support subDir parameter with capital D in CSI volumeAttributes by @dasomel

### Documentation

- Update CHANGELOG.md for v0.1.3 by @github-actions[bot]
- Update CHANGELOG.md for v0.1.4 by @github-actions[bot]
- Update CHANGELOG.md for v0.1.5 by @github-actions[bot]
- Add required volume mounts section to README by @dasomel
- Update CHANGELOG.md for v0.1.6 by @github-actions[bot]
- Update CHANGELOG.md for v0.1.8 by @github-actions[bot]
- Update README with CSI NFS PV support and bump chart to 0.1.8 by @dasomel
- Update CHANGELOG.md for v0.1.9 by @github-actions[bot]
- Update CHANGELOG.md for v0.1.10 by @github-actions[bot]
- Update CHANGELOG.md for v0.1.11 by @github-actions[bot]
- Update CHANGELOG.md for v0.1.12 by @github-actions[bot]
- Add namespace/PVC name directory pattern example by @dasomel
- Add recommended NFS mount options by @dasomel
- Update CHANGELOG.md for v0.1.15 by @github-actions[bot]
- Update CHANGELOG.md for v0.1.16 by @github-actions[bot]

### Features

- Add web UI as optional flag in run command by @dasomel
- Add PV/PVC status display and refresh button to Web UI by @dasomel
- Add audit logging support with Helm chart option by @dasomel
- Improve Web UI with sorting, nested dirs, and conditional audit tab by @dasomel
- Add actor and provisioner to audit logs by @dasomel

### Miscellaneous

- Bump Helm chart version to 0.1.6 by @dasomel
- Bump version to 0.1.10 by @dasomel
- Bump version to 0.1.11 by @dasomel

### Release

- V0.2.0 by @dasomel

## [0.1.3] - 2026-02-08

### Bug Fixes

- Use xfsprogs-extra for xfs_quota command by @dasomel

### Documentation

- Update CHANGELOG.md for v0.1.2 by @github-actions[bot]

## [0.1.2] - 2026-02-05

### Documentation

- Update CHANGELOG.md for v0.1.1 by @github-actions[bot]

### Features

- Add metrics service configuration to Helm chart by @dasomel

## [0.1.1] - 2026-02-05

### Bug Fixes

- Add util-linux for findmnt command in container by @dasomel

### Documentation

- Update CHANGELOG.md for v0.1.0 by @github-actions[bot]

## [0.1.0] - 2026-02-04

### Bug Fixes

- Update Go version to 1.22 for CI compatibility by @dasomel
- Use stable Go 1.22 and k8s.io/client-go v0.29.0 by @dasomel
- Resolve golangci-lint errors by @dasomel
- Update Go version to 1.22 in CI/CD workflows and Dockerfile by @dasomel
- Upgrade to Go 1.23 and fix remaining lint issues by @dasomel
- Update govulncheck to Go 1.23 and increase lint timeout by @dasomel
- Upgrade to Go 1.24 and update dependencies for security fixes by @dasomel
- Update govulncheck to Go 1.24 by @dasomel
- Add ref tag to Docker image metadata for security scan by @dasomel
- Handle long LVM device names in filesystem detection by @dasomel

### Documentation

- Update CHANGELOG.md for v0.1.0 by @github-actions[bot]


