# QuotaPolicy Custom Resource — Design

Status: types, generated deepcopy, the generated CRD manifest, and the
controller (resolution, effective-quota bounding, status write-back) are
all implemented, gated behind `--enable-quota-policy` /
`quotaPolicy.enabled` (default off). Types live at
[`internal/apis/quota/v1alpha1/types.go`](../internal/apis/quota/v1alpha1/types.go);
generated output is `zz_generated.deepcopy.go` in the same package and
[`charts/nfs-quota-agent/crds/`](../charts/nfs-quota-agent/crds/), both
produced by `make generate` (`go tool controller-gen`) and checked for
staleness in CI. The controller itself is
[`internal/quotapolicy`](../internal/quotapolicy) (pure resolution and
bounding logic, plus dynamic-client listing and status write-back), wired
into the agent's existing sync cadence from
[`internal/agent/policy.go`](../internal/agent/policy.go) — no separate
watch loop or work queue; see §11 below for what that means. `Drifted`
(#13) is implemented via an independent filesystem read-back, not the
enforcement cache — see "`Drifted`: independent read-back, not the
enforcement cache" below.

## 1. Problem

Today, quota policy for a namespace is *advertised* from up to two sources,
resolved by [`internal/policy.GetNamespacePolicy`](../internal/policy/policy.go)
in strict priority order:

1. a `LimitRange` with a `PersistentVolumeClaim` limit entry (`Max`/`Min`/`Default`)
2. the `nfs.io/default-quota` / `nfs.io/max-quota` namespace annotations

**Correction (post-controller-PR):** this section originally described a
third "global default flag" tier and framed this chain as *the* mechanism
governing quota size. Neither was accurate — `GetNamespacePolicy` never
implemented a global-default tier (the corresponding `--default-quota` /
`--enforce-max-quota` flags were removed as dead code once that was
discovered), and the whole chain only ever fed the web UI's advisory
Policies/Violations display (`internal/policy`'s `GetAllNamespacePolicies`
/ `GetViolations`), never actual filesystem quota sizing — `LimitRange`
remains real as an admission-time PVC size gate, but the two-tier
`GetNamespacePolicy` chain itself was informational only.

This is namespace-wide only — there is no way to give one PVC, or one group
of PVCs selected by label, a different bound than the rest of the
namespace — and it is imperative rather than declarative: the annotations
are values on a `Namespace` object, not a reviewable, GitOps-able resource
with its own status. Issue #13 asks for a CRD that closes both gaps, and
— since it turns out nothing before it actually enforced a size bound —
also closes the enforcement gap this section originally understated.

## 2. API group and scope

**Group: `quota.nfs.io`, version `v1alpha1`.**

The issue's own draft floats `storage.narwhal.io`, but the issue also states
the agent "must operate correctly without Narwhal" — coupling the API group
to another product's name contradicts that. Every annotation the agent
reads or writes today already lives under `nfs.io/`:
`nfs.io/project-name`, `nfs.io/quota-status`, `nfs.io/default-quota`,
`nfs.io/max-quota`. `quota.nfs.io` continues that namespace and keeps the
API self-contained.

**Namespace-scoped.**

| | Namespace-scoped (chosen) | Cluster-scoped |
|---|---|---|
| RBAC | Namespace owner manages their own policy with namespace-scoped RBAC (`Role`/`RoleBinding`); no cluster privilege needed | Requires `ClusterRole` — every user who can create one can affect every namespace |
| Matches the objects it governs | Yes — a policy governs PVCs in its own namespace, same relationship as `LimitRange` and `ResourceQuota` to their namespace | No — a cluster-scoped object governing namespaced objects is a weaker fit and harder to reason about ownership for |
| Platform-wide defaults | Not directly — a platform team applies the same `QuotaPolicy` object per namespace (identical spec, or templated via GitOps) | Would be a natural single object for "every namespace gets this floor/ceiling unless overridden" |

Cluster-scoped is deferred, not ruled out: the platform-wide-default use
case it would buy is already served today by the agent's global-default
flag (source `"Global"` in `NamespacePolicy`), so there's no functional gap
forcing a cluster-scoped kind now. If platform teams need policy templating
across many namespaces without hand-applying per namespace, that is better
solved later by a separate, deliberately-named cluster-scoped kind (e.g.
`ClusterQuotaPolicy`) than by adding a scope toggle to this one — namespace
admins should not have to reason about a resource that might not be
namespace-scoped depending on how it was created.

## 3. Precedence

QuotaPolicy is inserted **above** the existing three-source chain:

```
QuotaPolicy > LimitRange > Annotation > Global
```

It wins because it is the explicit, GitOps-managed declaration — the same
reasoning `LimitRange` already gets priority over the annotation for being
more structured and admission-integrated. `internal/policy.NamespacePolicy.Source`
already models "which source won" as a string; QuotaPolicy adds a fourth
value (`"QuotaPolicy"`) to that set. That change is not part of this PR — the
type is `internal/apis/quota/v1alpha1`, not `internal/policy` — but is noted
here since the doc is expected to state how the CRD relates to what exists.

### QuotaPolicy vs. LimitRange are different layers

This is the part most likely to be misread as "QuotaPolicy replaces
LimitRange." It doesn't, because they don't act at the same point:

- **`LimitRange`** is a Kubernetes-native **admission** control. It runs
  when a PVC is created and can reject or mutate the PVC's
  `spec.resources.requests.storage` before it ever reaches etcd. It has no
  opinion on what happens to the backing filesystem.
- **`QuotaPolicy`** (like the annotations before it) is **filesystem
  enforcement**, applied out-of-band by this agent after the PVC/PV exist,
  via `xfs_quota` / `setquota` / btrfs qgroups. It has no admission power —
  a PVC that already exceeds it is not rejected, only reported.

So "QuotaPolicy wins" means: when computing the *filesystem* quota bound to
enforce, QuotaPolicy's numbers are used instead of LimitRange's or the
annotations'. It does not mean QuotaPolicy can override what LimitRange
already admitted, and it does not make LimitRange irrelevant — LimitRange
still gates what PVC sizes are even accepted.

**The conflict that must not be silent:** if a QuotaPolicy's `maxQuota` is
larger than the namespace's `LimitRange` PVC max, the agent still enforces
the QuotaPolicy's (larger) filesystem quota — but that disagreement is a
misconfiguration signal (someone is asking the filesystem to allow more
than admission would ever let a new PVC request), so it is recorded as the
`LimitRangeConflict` condition on the `QuotaPolicy`, not silently resolved
by either capping QuotaPolicy to LimitRange's max or ignoring LimitRange.
Existing PVCs that were sized against a smaller LimitRange are unaffected
by this either way, since LimitRange never re-validates existing objects.

### QuotaPolicy vs. ResourceQuota: independent, not layered

`ResourceQuota` is a Kubernetes-native, namespace/API-level admission control
— including its StorageClass-scoped storage keys
(`<storageClassName>.storageclass.storage.k8s.io/requests.storage`). It is
enforced entirely by the API server at admission, before the agent (or
`QuotaPolicy`) ever observes the resulting PVC/PV. `internal/quotapolicy`
and `internal/agent` contain no reference to the `ResourceQuota` type
anywhere (verified by grep across both packages) — this is a deliberate
boundary, not an oversight, matching the design principle recorded when
issue #14's controller PR landed: "ResourceQuota = namespace/API-level
allocation ceiling," kept separate from "QuotaPolicy = backend/filesystem
quota enforcement desired state." `QuotaPolicy` must never replicate,
clamp against, or account for `ResourceQuota` totals — doing so would
duplicate (and could drift from) the API server's own accounting.

The two layers combine without needing a precedence rule because they gate
different things:

| ResourceQuota (admission) | QuotaPolicy (filesystem, post-admission) | Result |
|---|---|---|
| Denies the PVC create/resize | n/a — the object is never created/resized | No filesystem action; the agent never observes this PV change |
| Allows the PVC create/resize | Resolves an effective quota (`quotapolicy.EffectiveQuota`, [`bound.go:83`](../internal/quotapolicy/bound.go)) | The agent enforces that filesystem limit, unaware ResourceQuota was ever involved |

A `QuotaPolicy` `maxQuota` set above a namespace's `ResourceQuota` storage
cap is not a conflict the way a `LimitRangeConflict` is: it only means the
filesystem layer would *permit* a single PVC larger than the namespace's
aggregate ceiling could ever admit across all PVCs combined — which
`ResourceQuota` alone already prevents by refusing the PVC. There is no
status condition for this today, and none is proposed here: the agent
holds no `ResourceQuota` state to compare against, so producing one would
mean reading and re-deriving API-server accounting, the exact thing the
design principle above rules out.

### QuotaPolicy vs. StorageClass

`selector.storageClassNames` optionally scopes a policy to bound PVs whose
`pv.Spec.StorageClassName` is one of the listed names. It is ANDed with
`pvcName` or `labelSelector`; an omitted or empty list matches every class.
The agent reads neither PVC storage-class data nor a StorageClass object, and
does not need `storageclasses` RBAC. This is a policy-selection key only:

- Once a QuotaPolicy snapshot has resolved a class-restricted winner, it
  rejects a `pvpath.ToLocal` basename fallback before project-ID allocation,
  quota apply, or cache mutation, and writes `QuotaStatusFailed`.
  `StorageClassBinding=False` with
  `StorageClassBindingPathFallbackRejected` records that fail-closed result.
  Until the first attempt to list policies, a watched PV with a non-empty
  `spec.storageClassName` waits instead of applying raw capacity. After that,
  the rules in "When policies cannot be read" (§11) apply to every PV.
- The agent cannot verify that a resolved policy's backend assumption
  (XFS, ext4, or btrfs — chosen once, globally, via `--fs-type`) actually
  matches what a given StorageClass provisions. A cluster mixing
  StorageClasses backed by different filesystems has no per-StorageClass
  backend routing; the agent applies its single configured backend to
  every claim it enforces a quota for.
- StorageClass parameters such as `allowVolumeExpansion` are consumed
  entirely by Kubernetes and the CSI driver during resize admission — the
  agent never inspects the `StorageClass` object. It only reacts to the
  bound PV's *observed* capacity (see "PVC resize" below), which is
  already agnostic to how that capacity was reached.

This is open scope carried on issue #14, not attempted here — see §10 Open
questions, and the StorageClass-binding model (`spec.backendBindings[]`,
new `BackendResolved`/`BackendUnsupported`/`BackendOwnershipMismatch`/
`StorageClassUnmapped` conditions) proposed and then deliberately deferred
in that issue's discussion, since it needs its own host/export-identity
verification design, not just a new selector field.

### PVC resize

Kubernetes (StorageClass `allowVolumeExpansion`, the CSI driver, and PVC/PV
admission) decides independently whether a resize request is even
accepted, and completes it asynchronously. The agent does not participate
in that decision and does not size off the request: both the sync-cycle
resolution path (`resolve`,
[`internal/agent/policy.go:329`](../internal/agent/policy.go)) and
`resolveSizeBytes`
([`internal/agent/agent.go:1407`](../internal/agent/agent.go)) read
exclusively from the **bound PV's** `Spec.Capacity`, which only reflects a
resize once Kubernetes has actually finished it — never
`PVC.spec.resources.requests.storage` directly.

Once the PV's capacity changes, there is no separate "resize" code path —
it is observed and reconciled the same way a QuotaPolicy edit or a new PV
is:

1. The API server emits a `Modified` watch event for the PV.
   [`watch.go:273`](../internal/agent/watch.go) resolves it against the
   last sync cycle's cached policy snapshot
   (`resolveFromSnapshot`, [`policy.go:206`](../internal/agent/policy.go))
   rather than the raw new capacity — necessary for policy-only changes
   too, not just resize; see §11 "Reconcile cadence" for why skipping this
   would oscillate.
2. The resolved `effectiveBytes` and the PV are enqueued to the reconcile
   queue, which calls `ensureQuotaMutated`
   ([`agent.go:1063`](../internal/agent/agent.go)).
3. `resolveSizeBytes` computes the byte count to enforce (the
   QuotaPolicy-resolved value, or the PV's raw capacity when no policy
   matched), and `ensureQuotaMutated` rounds it to
   `quota.ExpectedEnforcedBytes` (`enforcedBytes`, `agent.go:1095`) before
   comparing it against what is already applied.
4. A larger value is applied unconditionally. A smaller value first goes
   through the shrink guard (§11 "Shrink guard: refusing a decrease below
   current usage") — a shrink reached via resize and a shrink reached by
   lowering `maxQuota` go through the identical check.

### Summary table

| Layer | Governs | Acts at | Enforced by | Relationship to QuotaPolicy |
|---|---|---|---|---|
| `ResourceQuota` | Namespace/API-level aggregate ceiling (incl. StorageClass-scoped storage keys) | Admission (PVC create/resize) | Kubernetes API server | Independent — not read by this agent (see above) |
| `LimitRange` | Per-PVC request min/max/default | Admission (PVC create) | Kubernetes API server | Outranked for filesystem sizing; disagreement reported via `LimitRangeConflict` (max-only, see gap below) |
| `StorageClass` | Provisioner, `allowVolumeExpansion`, resize eligibility | Admission (create/resize) + async provisioning | Kubernetes API server / CSI driver | Not read by this agent — known gap |
| `QuotaPolicy` | Filesystem hard-limit desired state (`defaultQuota`/`minQuota`/`maxQuota`+`enforceMax`) | Post-admission, out-of-band | This agent (`xfs_quota`/`setquota`/btrfs qgroup) | Wins for filesystem sizing among `internal/policy.GetNamespacePolicy`'s chain: `QuotaPolicy > LimitRange > Annotation > Global` |
| PVC resize | Observed PV capacity change | Post-admission, once Kubernetes completes it | This agent, reacting to `PV.Spec.Capacity` | Re-resolved through the same `EffectiveQuota` path as any other reconcile |

### What is enforced where, and known gaps

**(a) Enforced by this agent, at the filesystem layer:** the winning
`QuotaPolicy`'s resolved `defaultQuota`/`minQuota`/`maxQuota`(+`enforceMax`)
via `EffectiveQuota`, applied as an XFS/ext4/btrfs project quota, confirmed
by post-apply read-back (`ensureQuota` → `verifyQuotaOnDisk`), and gated by
the shrink guard (§11) on every decrease.

**(b) Enforced by Kubernetes independently, without agent involvement:**
`ResourceQuota` aggregate ceilings (including StorageClass-scoped storage
keys), `LimitRange` per-PVC admission min/max/default, and
StorageClass-driven resize eligibility/provisioning
(`allowVolumeExpansion`, CSI). None of these can be bypassed or
strengthened by `QuotaPolicy` — the agent has no admission power at all.

**(c) Known gaps (not connected, or not enforced, by either side today):**

- **No admission-time preflight/webhook.** A PVC that a `QuotaPolicy` will
  clamp (`enforceMax: true`) or merely flag (`enforceMax: false`) is never
  rejected or warned about at create/resize time — the outcome is only
  visible after the fact, via `QuotaPolicy` status conditions or PV
  annotations. Tracked on #14; no webhook infrastructure exists anywhere
  in this repo (confirmed: no `admission`, `webhook`, or `cert-manager`
  reference in `charts/` or `internal/`), and standing one up is
  materially larger scope than this design.
- **No StorageClass→backend binding or verification** (see above).
- **Admission-to-enforcement correlation, enforcement side closed (#14).** Every
  `ensureQuota`/`ensureQuotaMutated` reconcile attempt generates a
  fresh per-attempt `correlation_id` (`internal/agent/agent.go`'s `newCorrelationID`,
  `crypto/rand`-based) and stamps it on every `audit.Entry` and structured
  `slog` line that attempt produces, joining log lines and audit entries for the
  same attempt. To bridge the gap across retries and agent restarts without widening
  cluster privilege (no PVC writes, no Kubernetes Events, no new RBAC), each
  QuotaPolicy-shaped decision also produces a deterministic **decision ID**
  ([`internal/quotapolicy/decision.go`](../internal/quotapolicy/decision.go)).
  `ComputeDecisionID` computes a 16-hex-character short hash (64-bit truncated
  SHA-256) per `(PV, policy UID, policy generation, bound outcome, effective bytes)`.
  On a successful apply, the agent writes this ID to the PV annotation
  `nfs.io/policy-decision` (format `<policy-name>/<generation>/<outcome>/<id>`,
  e.g. `team-policy/2/ClampedToMax/3157d33801581c75`) within the exact same
  `updateQuotaStatus` call already updating `nfs.io/quota-status` and
  `nfs.io/enforced-limit-bytes` (zero extra API calls, no writes on failure,
  and removed when no policy applies). The same `decision_id` is stamped onto
  the audit entry's `policy` block (`policy.decision_id`) and the attempt's
  `slog.Info("Quota applied successfully", ...)` line.
  What remains open: admission-time correlation ID still absent (no webhook); #131 closes only the enforcement side.

  **Operator workflow to correlate admission to enforcement:**
  1. Inspect the bound PV from `kubectl describe pvc <pvc-name>` or:
     ```bash
     kubectl get pv <pv-name> -o jsonpath='{.metadata.annotations.nfs\.io/policy-decision}'
     ```
     This reveals which policy won, its generation, the bounding outcome, and the decision ID
     (e.g., `gold-policy/3/ClampedToMax/a90e2a988f28888e`).
  2. Search the agent audit log for that decision ID:
     ```bash
     grep '"decision_id":"a90e2a988f28888e"' /var/log/nfs-quota-audit.log
     ```
     This locates all apply attempts, verification results, and historical attempts
     sharing that exact policy decision across retries and agent restarts.
  3. Search structured agent logs:
     ```bash
     kubectl logs -n kube-system -l app=nfs-quota-agent | grep 'decision_id=a90e2a988f28888e'
     ```
     Joining the deterministic `decision_id` to the per-attempt `correlation_id` yields
     the complete execution trace.

  *(Note: QuotaPolicy `.status` recent-decisions list is omitted because status write-back
  is gated off on the per-reconcile enforcement path to prevent multi-node DaemonSet status
  flapping, and the CRD status schema has no recent-decisions field).*

- **No `ResourceQuota`-aware condition on `QuotaPolicy`.** Deliberate (see
  above), not merely unstaffed.
- **`LimitRangeConflict` minimum conflict detection is implemented.**
  `LimitRangeInfo` ([`internal/quotapolicy/status.go:83`](../internal/quotapolicy/status.go))
  carries both `MaxBytes` and `MinBytes`, wired from `pol.LimitRangeMin`
  ([`internal/policy/policy.go:50`](../internal/policy/policy.go)) via
  `internal/agent/policy.go:544` (`limitRangeInfo`). `setLimitRangeConflict`
  ([`status.go:290`](../internal/quotapolicy/status.go)) evaluates minimum
  conflicts with deterministic precedence: (1) max-conflict first
  (`ReasonExceedsLimitRangeMax`), (2) LimitRange min exceeds policy maxQuota
  (`ReasonBelowLimitRangeMin`), where every admitted PVC in this namespace
  will be enforced below its requested capacity (clamped to policy maxQuota), and
  (3) policy minQuota sits below LimitRange min (`ReasonMinQuotaBelowLimitRangeMin`),
  where the policy floor is unreachable (advisory).
- **A `BoundAdvisoryOverage` decision (`enforceMax: false`, claim exceeds
  `maxQuota`) is only logged, never recorded in status.** `resolve`
  ([`internal/agent/policy.go:365-369`](../internal/agent/policy.go)) emits
  a `slog.Warn` and nothing else when `EffectiveQuota` returns
  `BoundAdvisoryOverage` — `ClaimOutcome`
  ([`internal/quotapolicy/status.go:46`](../internal/quotapolicy/status.go))
  has no field for it, so it never reaches `QuotaPolicyStatus` and is
  invisible from `kubectl get quotapolicy -o yaml`; only the agent pod's
  own logs show it. A minimal fix (no CRD schema change) would add a
  `BoundOutcome`/`BoundDetail` pair to `ClaimOutcome` and fold it into an
  existing bounded sample (`matchedClaimSample`'s free-form fields, or a
  new bounded sample capped the same way as `failingClaims`) rather than a
  new top-level status field. Not implemented here for the same reason as
  above: the only call site that observes the decision (`resolve`) is in
  `internal/agent`.

### Worked example 1: QuotaPolicy `maxQuota` below a LimitRange minimum

Namespace `team-a` has a `LimitRange` requiring every PVC's storage request
to be between `5Gi` and `100Gi`. A `QuotaPolicy` in that namespace sets only
`maxQuota: 2Gi`, `enforceMax: true` (valid on its own — `minQuota` and
`defaultQuota` are optional and unset here, so no `XValidation` rule is
violated).

1. A PVC requests `10Gi`. Kubernetes admits it — `10Gi` is within the
   LimitRange's `[5Gi, 100Gi]` window; `LimitRange` has no knowledge of
   `QuotaPolicy` and never will.
2. The PV binds with `10Gi` capacity. The agent resolves the namespace-wide
   `QuotaPolicy` and calls `EffectiveQuota(10Gi, {maxQuota: 2Gi,
   enforceMax: true})` → `10Gi > 2Gi` and `enforceMax` is true → clamped to
   `2Gi` (`BoundClampedToMax`, [`bound.go:105-112`](../internal/quotapolicy/bound.go)).
3. The filesystem hard limit enforced is `2Gi` — 5x below the LimitRange
   minimum every admitted PVC in this namespace was required to request.
   **Every** PVC that can ever be admitted here (minimum `5Gi`) will be
   clamped to `2Gi`, unconditionally.
4. `LimitRangeConflict` on the `QuotaPolicy` reports `True` /
   `BelowLimitRangeMin`, because `2Gi` is below the LimitRange min
   (`5Gi`). While QuotaPolicy still wins on the filesystem and is enforced,
   this surfaces the misconfiguration in status so operators know every
   admitted PVC in this namespace will be enforced below its requested
   capacity (clamped to 2Gi).

### Worked example 2: resize above `maxQuota`, `enforceMax` true vs. false

A `QuotaPolicy` sets `maxQuota: 50Gi`. A PVC starts at `20Gi` (enforced:
`20Gi`) and is later resized by its owner to `80Gi`; Kubernetes/the CSI
driver completes the resize (StorageClass allows expansion) and the PV's
`Spec.Capacity` becomes `80Gi`, generating a `Modified` watch event.

**`enforceMax: true`:** `EffectiveQuota(80Gi, {maxQuota: 50Gi, enforceMax:
true})` clamps to `50Gi` (`BoundClampedToMax`). `ensureQuotaMutated`
compares the new enforced value (`50Gi`) against the currently-applied
value (`20Gi`) — this is a **grow** (`50Gi > 20Gi`), so it applies without
involving the shrink guard at all. Result: the PV/PVC report `80Gi`
capacity, but the filesystem hard limit is `50Gi` — a 30Gi gap that
persists until an operator raises `maxQuota` or disables `enforceMax`.
Nothing currently surfaces this gap as a status condition beyond the log
line noted above (only `AdvisoryOverage`, not `ClampedToMax`, is logged
today) — `kubectl get pvc` capacity and the enforced limit can silently
disagree indefinitely.

**`enforceMax: false`:** `EffectiveQuota(80Gi, {maxQuota: 50Gi,
enforceMax: false})` leaves the value at `80Gi` and returns
`BoundAdvisoryOverage` — `maxQuota` is advisory in this mode. `resolve`
logs a warning (`internal/agent/policy.go:367`) but proceeds with `80Gi`.
`ensureQuotaMutated` applies `80Gi` as a grow from `20Gi`; the filesystem
hard limit now matches the PV's full capacity, and the `maxQuota` overage
is recorded nowhere but the agent's own log stream (see the known-gap
entry above).

Neither branch goes through the shrink guard, because both are increases
relative to the previously-enforced `20Gi`; the guard only ever activates
on `enforcedBytes < currentEnforced` (§11).

### Cross-field bounds are enforced by the API server

`minQuota`, `defaultQuota` and `maxQuota` are checked against each other at
apply time via `XValidation` rules on the spec, so an inverted policy is
rejected by `kubectl` rather than discovered at reconcile time:

| Rule | Message |
|---|---|
| `minQuota <= maxQuota` | `minQuota must not exceed maxQuota` |
| `defaultQuota >= minQuota` | `defaultQuota must not be smaller than minQuota` |
| `defaultQuota <= maxQuota` | `defaultQuota must not exceed maxQuota` |

The rules go through the CEL `quantity()` library rather than comparing the
raw strings, because these are `resource.Quantity` values and naive string
comparison gets same-magnitude pairs backwards: by value `10Gi > 9Gi`, but
lexically `"10Gi" < "9Gi"` (the leading `"1"` sorts before `"9"`) — a
string-based rule would reject that valid ordering and accept its inverse.
Verified directly against a live Kubernetes 1.36 cluster: applying
`minQuota: 10Gi, maxQuota: 9Gi` (invalid by value) is rejected with
`minQuota must not exceed maxQuota`, and applying `minQuota: 9Gi, maxQuota:
10Gi` (valid by value, but the pair a naive lexical rule would reject) is
accepted. `quantity()` has been available and GA since Kubernetes 1.29,
comfortably below the 1.35/1.36 range this project targets, so there is no
version gate to guard.

Each rule guards on both of its operands being present. All three fields are
optional, so a rule that assumed one were set would reject valid policies
that simply omit it — a policy specifying only `maxQuota` is legitimate.

Verified against a real API server (v1.36.1) rather than by inspection: a
valid policy is accepted, `minQuota: 2Gi` with `maxQuota: 1000Mi` is
rejected (the case string comparison would have let through), an oversized
`defaultQuota` is rejected, and a policy carrying only `maxQuota` is
accepted.

## 4. Multiple policies matching one PVC

A PVC can be matched by more than one `QuotaPolicy` in its namespace (e.g.
one namespace-wide policy and one narrower label-selector policy). Resolved
deterministically, no randomness, in this order:

1. **Most specific selector wins**: an explicit `spec.selector.pvcName`
   beats `spec.selector.labelSelector`, which beats a namespace-wide
   (both-unset) selector. Encoded as `MatchKind` in the types
   (`PVCName` > `LabelSelector` > `NamespaceWide`).
2. **Tie → lowest `spec.priority` wins.** Convention: `0` is the strongest
   priority, matching Kubernetes' own `PriorityClass` and
   scheduler-extender conventions — *not* "higher number wins," which also
   exists elsewhere in the ecosystem (e.g. Envoy/Istio route priority in
   some configurations) and would be the wrong convention to silently pick
   without stating it. Default is `100`, leaving room to insert both above
   and below the default without renumbering everything.
3. **Still tied → lexicographically smallest resource name wins.** This is
   a name comparison (`metadata.name`), not a value comparison of the
   quotas themselves — it's a deterministic tiebreak, not a "smallest quota
   wins" policy choice.

**Auditability**: `QuotaPolicyStatus.MatchedClaimSample` records, for a
bounded sample of matched claims, the `MatchKind` that matched and — when
this policy lost — the name of the policy that won instead
(`ResolvedBy`). Reading every `QuotaPolicy` in a namespace and looking at
each one's sample is how an operator reconstructs "why did claim X get
quota Y" without a separate audit object. See §6 for why this is a sample
rather than an exhaustive list.

## 5. Conditions

`QuotaPolicyStatus.Conditions` uses `metav1.Condition` (the standard
`type`/`status`/`reason`/`message`/`lastTransitionTime`/`observedGeneration`
shape), `+patchStrategy=merge` on `type` like every other Kubernetes
condition list, so controllers and clients can patch a single condition
without clobbering the others.

| Type | Meaning | True | False |
|---|---|---|---|
| `Ready` | The policy object itself is well-formed and its selector resolves | selector valid | selector invalid (e.g. would-be mutually-exclusive fields, malformed label selector) |
| `Applied` | Every claim this policy currently wins for has the quota enforced | all won claims enforced | at least one won claim not yet enforced or failing |
| `Degraded` | One or more won claims are failing enforcement | failures present (see `FailingClaims`) | none |
| `Drifted` | The enforced filesystem quota no longer matches spec for one or more won claims | drift detected | none / not checked |
| `LimitRangeConflict` | This policy's quotas conflict with namespace `LimitRange` PVC limits (`maxQuota` exceeds LimitRange max, `maxQuota` below LimitRange min, or `minQuota` below LimitRange min) | conflict present | no LimitRange, or within it |

These are independent axes, not a single state machine — `Applied=True` and
`Drifted=True` together is a valid and meaningful combination (enforced now,
but something changed it since).

Reasons are a fixed vocabulary (`Reason*` constants in the types file:
`SelectorValid`, `SelectorInvalid`, `NoMatchingClaims`, `AllClaimsApplied`,
`PartiallyApplied`, `NotYetReconciled`, `EnforcementFailed`,
`FilesystemUnavailable`, `LimitsNotEnforced`, `PolicyUnavailable`, `ProjectIDExhausted`,
`UnsafeShrinkRejected`,
`QuotaDriftDetected`, `NoDrift`, `ExceedsLimitRangeMax`,
`BelowLimitRangeMin`, `MinQuotaBelowLimitRangeMin`, `WithinLimitRange`,
`NoLimitRange`) so that dashboards and scripts built against them don't rot
as the controller grows more call sites. `ProjectIDExhausted` anticipates
the collision fallback in `hashProjectName` running out of room, though the
controller PR may find it never needs to report that reason in practice —
it's included now so the vocabulary doesn't need a breaking addition for it
later. `UnsafeShrinkRejected` surfaces through `Degraded`/`FailingClaims`
like any other enforcement failure — see §11's "Shrink guard" for the
`ensureQuota`-level check that produces it.

## 6. Status: no usage, no history, bounded samples only

Issue #13 explicitly excludes usage and history from `QuotaPolicyStatus`.
What's included instead:

- `matchedClaims` / `appliedClaims` / `shadowedClaims` — plain counts, cheap
  to keep accurate on every reconcile.
- `failingClaims` — a **bounded sample, capped at 20 entries**,
  most-recent-first, of currently-failing won claims. It is a triage aid,
  not a log: entries reflect current failures only, and there is no
  guarantee a given failing claim stays in the sample as others fail too.
- `matchedClaimSample` — a **bounded sample, capped at 20 entries** (same
  cap, independent list) used for precedence auditing (§4).

Both caps are enforced by `+kubebuilder:validation:MaxItems=20` so oversized
status can't be written even by a buggy controller — `etcd` object size and
`kubectl get -o yaml` readability both degrade with unbounded per-item
status lists, which is the standard reason Kubernetes API conventions
recommend bounding list-shaped status.

**For usage over time, don't look at `QuotaPolicy` status.** Use:
- the agent's Prometheus metrics (`internal/metrics`) for current gauges, or
- `internal/history.Store`'s persisted snapshots (when `history.enabled` in
  the Helm chart) for trend data.

`QuotaPolicy` status answers "is this policy currently working," not "how
has usage under it changed."

## 6.5. REST facade (`/api/quota-policies`)

Issue #13 asks for a REST compatibility facade over the CRD, not a
separate API surface with its own state. `internal/ui/server.go`'s
`GET /api/quota-policies` is exactly that: it calls the same
`quotapolicy.List` the agent's own sync cycle uses, via the same
`dynamic.Interface` (`main.go` passes the one already constructed for
`--enable-quota-policy` into `ui.Options.DynamicClient` -- not a second
client), and returns the typed `v1alpha1.QuotaPolicy` objects as JSON
directly. There is no write path: the CRD (`kubectl apply` / GitOps) is
the only way to create or modify a `QuotaPolicy`, matching this design's
"CRD is the source of truth" principle (§1) -- a REST-side write path
would just be a second place `.spec` could be set from, which is exactly
what this design avoids. `enabled` in the response reflects whether a
dynamic client was configured at all (i.e. `--enable-quota-policy`), not
a separate flag that could drift from it. Returns `enabled: false` and an
empty list when unconfigured, including for the standalone `ui`
subcommand (`nfs-quota-agent ui`), which has no Kubernetes client of any
kind.

## 7. Relationship to what exists today

| Existing mechanism | Superseded? | Still works? |
|---|---|---|
| `nfs.io/default-quota` / `nfs.io/max-quota` namespace annotations | Unrelated to actual enforcement — these never fed filesystem quota sizing in the first place, only the web UI's advisory Policies/Violations display (`internal/policy`) | Yes, for that advisory display only — `GetNamespacePolicy` still reads them as source `"Annotation"`. `QuotaPolicy` is the only mechanism of the two that actually enforces a size bound. |
| `LimitRange` PVC limits | Outranked for the filesystem-enforcement value; unaffected as an admission control | Yes — still gates PVC creation exactly as before |
| `--default-quota` / `--enforce-max-quota` flags | Removed (not superseded — they were dead code before `QuotaPolicy` existed: `internal/policy.GetNamespacePolicy` never gained the "Global Default" tier its own doc comment described, so nothing ever read them) | No — removed. `QuotaPolicy`'s `defaultQuota`/`maxQuota`/`enforceMax` fields are the real replacement. |
| `nfs.io/project-name` on the PV | Unrelated | Yes — QuotaPolicy governs the size bound, not project naming/ID allocation, which is untouched |
| `nfs.io/quota-status` on the PV | Unrelated | Yes — this remains the per-PV applied/failed status; `QuotaPolicy` status is a policy-level rollup, not a replacement for the per-PV annotation |

**A `QuotaPolicy` that matches no claims, or that is deleted, does not
silently ignore the annotations people already set.** Because QuotaPolicy
only outranks the annotation chain *when it wins for a given claim*,
removing the `QuotaPolicy` (or narrowing its selector) causes
`internal/policy.GetNamespacePolicy`'s existing LimitRange/Annotation/Global
chain to take back over for the now-unmatched claims — there is no state
where a claim has no effective policy because a QuotaPolicy briefly existed
and is now gone.

**Migration path**: adopting QuotaPolicy is additive and reversible.
Existing namespaces with only annotations keep working unchanged (source
stays `"Annotation"`). To migrate one namespace, create a namespace-wide
`QuotaPolicy` (empty `selector`) with the same `defaultQuota`/`maxQuota`
values as the existing annotations, verify `status.appliedClaims` matches
expectations, and then remove the annotations at leisure — removing them
before or after creating the QuotaPolicy makes no functional difference,
since QuotaPolicy already outranks them while both exist.

## 8. Conversion strategy

Single version, `v1alpha1`, while in alpha. Only additive changes are
permitted within it (new optional fields, new enum values, new condition
types/reasons) — no field removal, no semantic change to an existing
field's meaning, no renaming. There is no conversion webhook, because there
is no webhook infrastructure anywhere in this repo today (confirmed: no
`admission`, `webhook`, or `cert-manager` references in `charts/` or
`internal/`) and adding one is a materially larger scope than this design.

A `v1` would be warranted once the shape has run in the field long enough
to be confident selector semantics, precedence rules, and the condition
vocabulary won't need a breaking change — realistically after the
controller PR has been deployed and iterated on for at least one release
cycle. At that point, conversion would need:

1. A `Hub`/`Spoke` conversion implementation (controller-runtime's
   `conversion.Convertible`), with `v1alpha1` (or whichever version proves
   most stable) as the hub.
2. A `ConversionReviewVersions` webhook registered on the CRD, which
   requires standing up webhook serving (TLS via cert-manager or a
   self-managed cert, a `Service`/`Deployment` for the webhook endpoint) —
   none of which exists in this repo yet, so it is new infrastructure, not
   a small addition.

## 9. Types summary

| Type | Purpose |
|---|---|
| `QuotaPolicySelector` | `pvcName` (most specific) XOR `labelSelector`, optional `storageClassNames` AND condition, or neither for namespace-wide |
| `QuotaPolicySpec` | `selector`, `priority`, `defaultQuota`/`maxQuota`/`minQuota` (`resource.Quantity`), `enforceMax` |
| `FailingClaim` | One entry in the bounded failing-claims sample |
| `MatchedClaim` | One entry in the bounded precedence-audit sample |
| `QuotaPolicyStatus` | `observedGeneration`, `conditions`, counts, the two bounded samples |
| `QuotaPolicy` / `QuotaPolicyList` | The CRD root types; `kubebuilder:object:root` + `subresource:status` markers present for the future `controller-gen` run |

All quantities are `resource.Quantity` (`k8s.io/apimachinery/pkg/api/resource`,
already an indirect dependency via `k8s.io/api`), never `int64` or `string`,
so they parse/print with the same `Ki`/`Mi`/`Gi` suffix conventions as every
other Kubernetes quantity field and so `kubectl` and generated clients
handle them natively.

`QuotaPolicy` and `QuotaPolicyList` implement `runtime.Object` via the
generated `DeepCopyObject`/`DeepCopyInto` in `zz_generated.deepcopy.go` (see
the package doc comment in `types.go`, and the compile-time
`var _ runtime.Object = &QuotaPolicy{}` check next to it). `GroupVersion`/
`SchemeBuilder` registration is still not done — that wiring, and the
client/lister that would use it, belongs with the controller PR.

## 10. Open questions

- **Admission-time rejection remains a design decision.** See
  [ADR-0001](adr/0001-quotapolicy-admission-webhook.md) for the options and recommendation.
- **Cluster-scoped follow-on (`ClusterQuotaPolicy` or similar).** Discussed
  in §2 as deferred, not designed here.
- **What happens to `status` when a `QuotaPolicy` is created but its
  namespace doesn't exist yet, or is being deleted.** Kubernetes namespace
  lifecycle should make this rare (you can't normally create a namespaced
  object in a Terminating namespace), but the exact status shape for that
  edge isn't designed.
- **Whether `ProjectIDExhausted` is reachable in practice** given the
  existing collision-fallback behavior in `hashProjectName`, or whether the
  controller PR finds it never needs that reason — see §5.
- **Rate/order of reconciliation when many `QuotaPolicy` objects in a
  namespace change at once** (e.g. a bulk priority renumbering) is a
  controller-implementation concern, not a types/API concern, and is left
  to the follow-up PR.

## 11. Controller implementation

This section documents the controller PR (`internal/quotapolicy`,
`internal/agent/policy.go`) — the parts of §4–§6 above that needed a
concrete choice once actually implemented.

### Effective-quota semantics

`quotapolicy.EffectiveQuota(requested, spec)` computes the size to enforce
for a claim once `quotapolicy.Resolve` has picked a winning policy, applied
in this order:

1. Start from `requested` (the PV's own capacity). If `requested <= 0` and
   `spec.defaultQuota` is set, start from `defaultQuota` instead.
2. If `spec.minQuota` is set and the value is below it, raise to
   `minQuota`.
3. If `spec.maxQuota` is set and `spec.enforceMax` is `true` and the value
   exceeds it, clamp to `maxQuota`.
4. If `spec.maxQuota` is set and `spec.enforceMax` is `false` and the value
   exceeds it, the value is left unchanged — `enforceMax: false` means
   `maxQuota` is advisory, not a hard cap — but the overage is recorded
   (`quotapolicy.BoundDecision`) so the caller can log/report it rather than
   it passing unremarked.

minQuota is applied before maxQuota; since the CRD's `XValidation` rules
already reject `minQuota > maxQuota`, `defaultQuota < minQuota`, and
`defaultQuota > maxQuota` at admission time, raising to `minQuota` can never
itself push a value from a real, admitted `QuotaPolicy` back above
`maxQuota` — the two outcomes are mutually exclusive in practice for a valid
object.

### Shrink guard: refusing a decrease below current usage

#3/#14 both ask that a `QuotaPolicy` change reducing `maxQuota` below a
claim's *current* usage not be applied silently. Project quota is
inherently non-destructive here — none of the xfs/ext4/btrfs backends ever
delete or truncate existing files when a hard limit drops, they only
reject future writes once usage already exceeds the new limit (`EDQUOT`) —
so the risk isn't data loss, it's an operator changing a policy and
unknowingly cutting off a tenant's writes with no warning.

`ensureQuotaMutated` checks this immediately before calling into the
filesystem backend, whenever the new size is either a genuine decrease
(`enforcedBytes < currentEnforced`, `isShrink`) or a **suspected
brownfield** claim — one the agent has never recorded a quota for at all
(`currentEnforced == 0`) but whose startup-time usage snapshot already
exceeds the new request (`suspectBrownfield`,
[`agent.go:1210-1211`](../internal/agent/agent.go)). The second case (#90(a))
matters because a directory holding real data but with no quota ever
applied — a pre-existing export brought under agent management, or the
agent's first deployment against a server that already has data — would
otherwise bypass the guard entirely, since "no prior quota" alone looks
identical to "brand new, empty claim."

`currentUsageBytes` ([`agent.go:1345`](../internal/agent/agent.go)) reads
`status.GetReportedUsage`, not `GetDirUsages`: it propagates a report
failure as `ok=false` instead of substituting `GetDirUsages`'
`filepath.Walk` apparent-size fallback, and has no such fallback of its
own. The decrease is refused when current usage exceeds the *enforced* new
limit (`expectedEnforcedBytes`/`enforcedBytes`, rounded as the filesystem
holds it: whole KiB, on XFS then whole blocks — the same class of mismatch
the #10 CRITICAL rounding bug was) — not the raw requested value, and not
some percentage margin below the old one.

A refusal doesn't touch `appliedQuotas` or the filesystem at all — the
previous quota stays in force exactly as before — and surfaces through the
same `EnforcementErr`/`FailingClaims` machinery every other enforcement
failure uses, with `Reason: UnsafeShrinkRejected`, rather than a new status
field.

**Fail-closed on unknown usage (since #90(b)).** An earlier version of this
guard treated an unreadable usage report as "no evidence this is unsafe"
and let the shrink through. That was wrong for two reasons an independent
review caught: `GetDirUsages` (which the guard used to call) swallows a
report error and substitutes the same undercount-prone `filepath.Walk`
fallback described below, so the guard was rarely even seeing `ok=false`
in practice — and when it did, "unknown" was being treated as a safe "no"
for a check that exists specifically to answer "would this immediately cut
off writes." The guard now rejects (`ok=false || used > enforcedBytes`,
[`agent.go:1222-1223`](../internal/agent/agent.go)) whenever usage can't be
confirmed, holding the previous quota rather than risking an unverified
decrease.

**A row approves only for the directory's own project (#371).** A report row
is the usage of the project the projects file gives the path, which need not
be the one the directory carries (an older file restored, or a directory
removed and created again). So where a row would approve, on XFS and ext4, the
agent asks the kernel for the directory's project ID, after reading the usage,
and requires it to be the only ID the file gives that path. Otherwise the row
counts as absent: an own limit is refused, and a limit that is not this PV's own
or a brownfield claim is measured. A directory swapped after that check is not seen, and the
ID on the directory does not show that everything below it is tagged. A
takeover of stale mappings asks the same before it trusts a row, and otherwise
measures the claimed directory through the same walk, without `a.mu` and with
the same budget and refusal cache; another path of the old mapping that still
exists without a row of its own refuses the takeover. Under an unknown policy
the report's limit is applied again, or the capacity where it shows none, only
if the directory carries no other ID.
A grow or an unchanged size is applied without looking at the data of a
directory that carries the volume's own project ID, or none.

**A directory with another project's ID is measured first (#380).** An apply
moves the whole tree to the volume's project. So before any apply on XFS or
ext4 that would not stop at a mapping conflict (the projects file gives the
path only the volume's own line, or none), the agent reads the directory's ID.
The volume's own is the one this process applied for the PV there, the one the
projid file gives its name, or the one an apply would pick now. Any other ID
has the directory measured, as below, and the apply is refused as
`UnsafeShrinkRejected` if the data does not fit or cannot be measured, or if
another `Bound` PV on the directory is applied with that ID: the one this
process recorded for it, or after a restart its `applied` annotation with the
ID of its project name. A `failed` PV has no such claim, so two PVs cannot keep
each other from the directory. Such a PV also bars one that left their shared
project name, although the ID was its own, unless it is the ID about to be
applied. A new directory under a
tagged one inherits that ID on XFS and gets its limit after one walk. Where
the apply does conflict, the takeover of stale mappings judges it as above.

**A limit that is not the PV's own does not refuse for ever (#318, #377).** A
smaller size than one seen at start-up, or held by the entry of a deleted or
`Released` PV, is measured where the report has no row to decide it. Not where
another `Bound` PV (one being deleted included) is on the directory, by the
same path mapping as the overlap check: the limit is that volume's. A PV
recreated under the same name is served by that name's entry as its own.

**Two PVs with one project name on one directory (#381)** set the same limit,
so the smaller one would undo the larger in every sync. With a report row, a
size below the limit in force is therefore refused while another `Bound` PV of
the same `nfs.io/project-name` claims a limit above it, and the error names it
(XFS and ext4). A PV claims what this process applied for it, or after a
restart what its `applied` status and `nfs.io/enforced-limit-bytes` say. A PV
refused for this reason alone, with data that fits, gives up its claim until a
size is applied for it, so lowering all of them ends with all applied. One
refused for its data, or `failed` for any other reason, keeps it.

The costs. The limit can be below its final size for up to one sync when the
larger PV is lowered below another: the other is not applied at that moment and
is judged again afterwards. The lowered size is set only if the data fits it.
The same happens after a restart when the larger PV's first apply fails. PVs
lowered together to different sizes, with data between them, stay refused, as
does a smaller one beside a larger one refused for its data: delete or re-point
all but one, or give them different names. A PV this agent does not manage
counts too. Under different names the first PV applied can still be lowered and
the others fail as before. On btrfs two PVs on one subvolume still set the same
limit whatever their names.

A directory with another ID that cannot be walked within the time limit stays
refused. Check with `du -s` that the data fits, then give the directory the ID
the error names (`not the <ID> of PV <name>`): `chattr +P -p <ID> <dir>` on
ext4, `xfs_quota -x -c 'project -s -p <dir> <ID>' <mount>` on XFS. The next
sync applies it.

A directory whose measurement was refused is measured again until it fits,
whatever start-up knew and whichever PV asks, unless a limit this PV's own
entry holds is in force. Otherwise repairing the projects file after the
refusal would have the size applied without a look at the data. The refusal is
kept in memory: a restart or a fail-over forgets it, and the PV's status then
has it looked at under D51 (below). A directory that no walk can finish in time
stays refused until then.

**A new PV's directory is looked at (D51, #385).** A PV that appears after the
agent started can be put on data nobody has looked at: the old PV is deleted,
its lines and limit are gone, and the data came after the start. Before the
first apply of a PV that was not `Bound` in the agent's first full list, with no
limit known to be in force, the agent reads at most one entry of the directory.
Empty: applied as before. Not empty, or not readable:

- the directory's own report row shows usage: applied if it fits, else refused;
- the row shows a limit: applied as before;
- no such row (a row with nothing used and no limit says nothing about data
  written before the directory got its project ID): the directory is walked, as
  below, within the same time limits and queue.

Only evidence refuses such a PV: more bytes than the limit, the sum of a walk
cut short included. A walk that fails with a sum that fits applies the limit,
logs one `WARN`, is not made again and is not remembered as a refusal. Data the
walk did not reach is then only reported (`UsageAboveLimit`). A refused PV is
walked again after the interval below, or at once for a larger limit.

This lenient rule covers only that look. Where the directory is suspicious for
another reason (usage seen at start-up, another project's ID, a remembered
refusal, a limit that is not this PV's own), a failed walk still refuses. There
too a row with nothing used and no limit does not approve for a new PV.

The cost for an empty directory is that one read. A new PV with data costs one
report command, two if its row shows nothing used, and one walk.

**A refusal outlasts a restart.** A PV whose status says `failed` with
`UnsafeShrinkRejected`, in the first list or later, is looked at the same way
while the start-up snapshot and the report show no limit on its path. Waiting
for its walk, it keeps that status. A walk that fails with a sum that fits
applies the limit, so a restart stays the way out for a tree no walk can finish,
unless the start-up snapshot saw more than the size: that stays strict.
A status written over the refusal (`PolicyUnavailable`, `LimitsNotEnforced`, an
apply error) before a second restart loses it. PV annotations are cluster-scoped
writes; a wrong one costs a report read and a walk, and leaves a PV without a
limit only where its data is over the size.

Not looked at: other PVs of the first list, restarts and grows. A PV created
while the agent was down is in that list and is left to the start-up snapshot;
with data that arrived after the start it gets its limit.

**A directory with no project is measured (#306).** The startup snapshot
is never refreshed, so on its own it kept refusing a directory that had been
removed and created again. When the claim is suspected brownfield and the
report was read but has no row for the path, the agent walks the directory
now, without holding `a.mu`, runs the attempt again and decides on what it
measured: at or below the enforced limit it applies, and the measured usage
replaces the snapshot entry, so a later smaller request is still guarded;
above it, or when any part cannot be read, or when the path is not the same
real directory before the walk, after it and when the attempt is run again, it
refuses. Hard-linked files are counted once, as in the snapshot. A report that
cannot be read still refuses without a walk.

A refusal is reused, and its message says when the directory was measured,
while the PV object (UID) and the directory (device and inode) are the same
and less than 10 times the last walk's duration has passed, at least 30
seconds and at most 5 minutes. Only a new PV object, another directory, or a
larger limit that covers the last measurement ends that wait. A periodic sync
pass with directories waiting (below) queues the first two behind them; the
covering limit is walked without queuing, while the pass has walk time. Nothing
inside the directory shortens the wait, its modification time included,
because a tenant controls it: removing data, even a top-level file, is seen
after that interval (30 seconds for a quick walk), plus the wait for the next
reconcile.

One walk, and all walks of one periodic sync pass together, are limited to
`min(1m, sync interval x 4 / 2)`, half the liveness threshold: 10 seconds at
`--sync-interval=5s`, 1 minute at 30 seconds or more. A directory the pass has
no time left for keeps its earlier refusal, or is not measured yet, and joins a
queue. While the queue is not empty, a pass walks only its earliest joiners and
every other directory joins behind them, so it is served in arrival order: with
n volumes each directory that needs a walk is walked within n+1 passes (one
more for each queued volume that stops needing a walk). A walk that had a whole
budget and did not finish is a refusal and leaves the queue. A directory not
measured yet is not applied, but it is not a refusal either: no status, Event
or warning is written for it (a PV saying applied is set to failed), so the one
warning goes to the measured refusal. A watch event measures it outside the
pass budget. A refusal that rests on the last recorded usage says whether that
is the startup snapshot or a measurement, and when. The check runs between directory entries, so it cannot
interrupt a hung system call or the listing of one very large directory. A
tree that cannot be walked in time stays refused until the agent restarts,
when the startup snapshot, which has no deadline, is taken again. A walk ended
by shutdown or cancellation is not a refusal: nothing is cached, audited or
written to the PV.

**Known, accepted gap**: usage is sampled once, synchronously, inside the
same `a.mu`-held critical section that then calls `applyQuota` — an NFS
client can still write between the sample and the apply, so this narrows
the unsafe-shrink window without closing it completely (closing it fully
would need transactional filesystem semantics this agent doesn't have).
A measured directory (#306) is sampled before the lock is retaken, so its
window is longer; once the limit is applied, the kernel refuses further
growth past it.
The sparse/preallocated-file undercount risk described in earlier
revisions of this section no longer applies to this guard specifically:
`GetReportedUsage` reads the quota subsystem's own report
(`xfs_quota report` / `repquota` / `btrfs qgroup show`) with no
`filepath.Walk` fallback, so it does not inherit `GetDirUsages`/
`GetDirSize`'s apparent-size undercount — that risk remains real for
`GetDirUsages`' other callers (`/metrics`, the web UI), just not for this
guard.

### Reconcile cadence, and why the watch path resolves against a cache

`QuotaPolicy` is fully *resolved* only on the agent's existing
`syncAllQuotas` cadence — there is no second watch loop or work queue for
that, since `ensureQuota` already serializes every PV through the agent's
single mutex and there is exactly one agent instance per node. But the
watch path (`internal/agent/watch.go`) still needs to *use* that
resolution, not ignore it, for a subtle reason: `ensureQuota` writes the
`nfs.io/quota-status` annotation onto the PV it just enforced a quota on,
which generates a `Modified` watch event for that same PV. If the watch
handler responded to that event with the PV's raw capacity (no policy
context at all), it would immediately re-apply the unclamped size and undo
whatever the sync just enforced — the agent fighting itself, oscillating
between clamped and unclamped every cycle, spending most of the interval
*unclamped*.

The fix: `beginQuotaPolicyCycle` publishes a `resolvedPolicySnapshot` (the
namespace→policies map and the PVC labels needed to match them) each sync
cycle, guarded by `QuotaAgent.mu`. `watch.go`'s Added/Modified handler calls
`resolveFromSnapshot(pv)`, which runs the same `quotapolicy.Resolve` /
`EffectiveQuota` the sync path uses, against that cached snapshot, before
calling `ensureQuota`. This means:

- A watch event between sync cycles resolves policy correctly (lagging the
  policy set itself by at most one sync interval — acceptable, and honest,
  since nothing claims tighter freshness).
- The specific oscillation above cannot happen: the watch handler computes
  the *same* effective size the last sync did for an unchanged claim, so
  `ensureQuota`'s cache-hit early return fires and nothing is reapplied.
- With the feature off, `resolveFromSnapshot` returns 0 — apply the PV's own
  capacity. With no usable snapshot it reports the policy as unknown instead;
  see the next section.

The published snapshot's maps are never mutated after construction, so the
watch goroutine reading them concurrently with a sync cycle running in the
main loop is safe without extra locking beyond the pointer swap itself.

### When policies cannot be read

"No policy matches" and "the policy is unknown" are different answers. Until
#291 a failed list counted as the first, so one API error replaced every
policy limit with the PV capacity, and the shrink guard could then keep the
old limit from coming back.

| What failed | What the agent uses | Limits |
|---|---|---|
| Listing `QuotaPolicy`, after an earlier success | The last policies and labels it read | As those policies say; changes made meanwhile are not seen |
| Listing PVCs in one namespace | That namespace's last labels | As above |
| Either one, with nothing read before that decides the claim | The policy is unknown | A limit already in force is neither raised nor lowered. A volume without one gets the best size that is known: the winner among policies that do not select by label, else its PV capacity |

A claim is unknown only if a `labelSelector` policy that could win for it
depends on labels that were not read, or if no policies were ever read.

For an unknown claim, only a limit that this process applied for the same PV
counts as proof. Otherwise the agent reads the live on-disk limit and applies
that same value again: the number does not move, but a directory that was
deleted and recreated under the same path is bound to it. The startup snapshot
is not used, because paths are removed and reused after it was taken.

On XFS and ext4 the on-disk limit is found through `/etc/projects`, so it may
be another project's. The check uses the project IDs the report was placed
with:

| Directory | The file gives the path | Result |
|---|---|---|
| carries a project ID | that ID alone | the limit found is applied again |
| carries a project ID | anything else | nothing is applied |
| carries none | no ID, or only the one an apply would use | the limit found is applied again |
| carries none | any other ID | it has no limit in force: the one found is ignored |
| ID cannot be read | no ID, or only the one an apply would use | the limit found is applied again |
| ID cannot be read | any other ID | nothing is applied |

Where the one found is ignored, the PV capacity, or a limit this process
applied for the PV, takes the normal path: the stale lines are taken over only
if nothing uses them, and the shrink guard looks at the data, also against the
usage seen at start-up. Only a limit that is applied again goes past the guard;
everywhere else the limit known from start-up or an earlier apply counts, as
with a readable policy (#377). That includes its gap: a stale limit below the
capacity makes the apply a grow, which is not checked against the data. Where
nothing is applied, the warning and the error name the IDs. They ask for the
file to be repaired, unless the file gives the path only the volume's own ID,
or no ID, and the directory carries another: once the policy can be read the
size is handled as usual, and can be refused as `UnsafeShrinkRejected`. A limit this process applied for the PV is restored where the report
shows no limit for the path, whatever the file says, or where the directory has
none in force. It is not restored on a directory that carries another project's
ID, whatever the file says: that would move that project's files to this volume
without a look at the data.

A PV whose requested size differs from the limit kept in force is `failed`
with reason `PolicyUnavailable` until policies can be read again. The status of a
`QuotaPolicy` is not written from stale or missing input.

Limits that remain: a volume that got a size this way can grow past the bound
of a policy that is read later, and the shrink guard then refuses the bound.
If the on-disk limits cannot be read either, or `/etc/projects` or
`/etc/projid` is missing or empty while the filesystem reports a limit that
cannot be placed, nothing is applied, so a new
volume stays without a limit until one of the two reads works. On btrfs,
turning quotas off drops the limits; if the agent also restarts while policies
are unknown, it no longer knows the old value. If the CRD itself is absent, the API answers "not found", which
still means "there are no policies".

### Multi-writer status: this chart's DaemonSet can run on several nodes

`charts/nfs-quota-agent/values.yaml`'s `nodeSelector` comment explicitly
supports several NFS server nodes ("add each node's label here"), meaning
several `QuotaAgent` instances can be `--enable-quota-policy` at once. Left
unaddressed, this breaks `QuotaPolicy` status two ways:

1. **Honesty**: `syncAllQuotas` lists PVs cluster-wide, but a given node
   only has a local directory for the claims its own export backs. Without
   filtering, every node would compute the *same* `matchedClaims` (it lists
   the same policies) but a *different* `appliedClaims` (only the claims it
   can actually enforce) — and, worse, `ensureQuota` returning `nil` on a
   missing directory (a deliberate, correct "not mine to enforce" skip, not
   a failure) would get counted as a successful application if nothing
   distinguished it, making `Applied=True` a false statement. Fixed with a
   `hasLocalDir` check in the `syncAllQuotas` loop: a claim without a local
   directory is (a) excluded entirely from this node's resolution when
   `quotaPolicySingleWriter` is false — some other node presumably owns it
   — or (b) resolved and recorded as a real failure
   (`errLocalDirectoryMissing` → `ReasonFilesystemUnavailable`) when
   `quotaPolicySingleWriter` is true, since then there *is* no other node to
   blame it on.
2. **Convergence**: even with (1)'s honest, per-node counts, N nodes each
   calling `UpdateStatus` with their own correct-but-partial view would
   still make the object's status flap between N different snapshots every
   cycle, never settling — which reads as an intermittent bug, not a
   deliberate degradation, and is worse than not reporting.

The fix for (2): `finishQuotaPolicyCycle` writes status only when
`quotaPolicySingleWriter` is `true` (flag: `--quota-policy-single-writer`,
chart: `quotaPolicy.singleWriter`, both default `false`). Left `false`
(the default, since the chart's own multi-node support means this can never
be safely assumed), the agent still enforces quotas exactly as resolved —
only the `QuotaPolicy` *status* write-back is skipped, logged once, not
silently. Real leader election (a `coordination.k8s.io` Lease) would let
this work unattended on multiple nodes without an operator declaration, but
that needs its own RBAC grant and is a materially larger change than this
PR; left as a follow-up.

`quotapolicy.WriteStatus` also retries once on `apierrors.IsConflict`
(re-`Get`, re-apply, re-`UpdateStatus`) — a `Get`-then-`UpdateStatus` can
still lose a race against whoever manages the CR's spec even with a single
`QuotaPolicy` writer, and that's a benign, common race that shouldn't fail
the whole sync cycle.

### `Drifted`: independent read-back, not the enforcement cache

`Drifted` is now set (#13), once #10 added the read-back mechanism §5's
"if you cannot determine it cheaply and honestly, omit the condition
entirely" rule was blocking on: `syncAllQuotas` independently reads back
the filesystem's actual project quota (`xfs_quota report` / `repquota` /
`btrfs qgroup show`, fetched once per sync cycle and reused across every
matched claim, not once per claim) and compares it against what the
policy currently specifies — deliberately *not* the agent's own
`appliedQuotas` cache, which only reflects what the agent last believes it
applied, not an independent observation of on-disk state.

A claim `ensureQuota` actually mutated this same cycle is excluded from
the check: its own apply-time read-back (#10's `verifyQuotaOnDisk`)
already confirmed it moments ago, and comparing it against a
report snapshot that may predate that exact mutation would misreport a
brand-new, correctly-applied value as drift (an independent review caught
this as the first version's most serious bug before it shipped). Only
claims that were untouched this cycle — genuine cache hits, where nothing
about their on-disk state could have changed as a side effect of this same
sync — are compared against the shared snapshot.

`Drifted` has three states, not two: `True` (confirmed mismatch — see
`status.driftedClaims`), `False` (checked, and every won claim matched),
and `Unknown` (the report itself couldn't be read this cycle — a
transient `xfs_quota`/`repquota`/`btrfs` failure). `Unknown` exists
specifically so a report outage can't masquerade as a healthy `False`;
an operator relying on this condition needs to be able to tell "checked,
fine" apart from "couldn't check."

**Known, accepted gap**: the shared report snapshot can still be stale
relative to a mutation the *watch path's* reconcile queue makes
concurrently, in a separate goroutine, to a claim this same cycle also
drift-checks against it. The exclusion above only covers mutations this
same `syncAllQuotas` call itself makes (via `ensureQuotaMutated`'s own
return value — not an inferred before/after cache comparison, which an
earlier version used and which turned out to be vulnerable to the same
kind of race). Fully closing the concurrent-watch-path case would mean
either re-fetching the report per claim (defeating the fetch-once
optimization) or locking a claim's check against concurrent
reconciliation of that same claim, which the reconcile queue doesn't
currently expose a hook for. The failure mode is a spurious `Drifted=True`
for one claim, self-correcting on the next cycle — not a missed real
problem or an enforcement error.

A lost mapping line (XFS and ext4) removes the claim's row from the report, so
the claim reads `Drifted=True`. When the full sync writes the line back (two
syncs in a row without it, only for a directory that still carries the project
ID, no quota command, no limit change) it skips that
claim's drift check for that pass, whose report may be older than the line.
Where it cannot write the line (conflicting lines: a `QuotaDrifted` Event, the
claim otherwise unchanged; a recreated or re-tagged directory: no line) the
condition stays. See [troubleshooting](troubleshooting.md#enforcementfailed).

### RBAC: two new grants beyond the CRD-only ClusterRole, both gated on `quotaPolicy.enabled`

Resolving `spec.selector.labelSelector` needs each claim's PVC labels, which
the agent did not previously read at all. The ClusterRole now also grants
`get`/`list`/`watch` on core `persistentvolumeclaims`, matching the verb set
already used for `namespaces`/`limitranges`/`resourcequotas`. The
`quotapolicies`/`quotapolicies/status` grants were already present from the
CRD-only PR and didn't need widening. All three QuotaPolicy-related rules
are wrapped in `{{- if .Values.quotaPolicy.enabled }}` in
`clusterrole.yaml`: this branch's own history already removed a
cluster-wide `PersistentVolumeClaim` read rule once because nothing called
it, and granting cluster-wide read on other tenants' PVC names/labels
unconditionally — to every existing deployment that has this feature off by
default — would repeat that defect for zero capability gained. Verified by
rendering both ways: `quotaPolicy.enabled=false` produces a ClusterRole with
none of the three rules; `=true` produces all three.
