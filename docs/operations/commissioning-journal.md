# Physical commissioning restart journal

The commissioning build of `fleet-multiplane` reads one local
`DeviceCommissioningJournal` from `fleet-coordination` for both worker and
observer. It is neither propagated by Karmada nor owned by the handoff. The
name is `device-<first 32 hex>.<last 32 hex>` of SHA-256 over the exact Device
UID. The site owner's read-only enrollment ledger independently pins the API
object UID. Other execution profiles still use their existing filesystem store.

Admission compares the current owner decision and stores the exact assignment
digest, input digest, operation name/kind/UID, custody UID and fence. The
worker acquires a non-expiring claim; before each send it records the intended
step. Writes go only to `/status` with the observed resourceVersion and UID.
Losing a write race or its response does not authorize a send. The journal
contains no BMC credential or installation payload. Workers never write public
operation status. The observer still reports evidence through handoff status;
the coordinator validates it and owns the public outcome.

## Enable only for reviewed, never-used history

1. Freeze new work. Verify no previous worker can reach this hardware, no
   admission, pending action or occupied allocation exists, and the owner has
   independently verified the bound target and pristine zero-fence history.
   Missing history is **not** virgin history. Do not make a blank file/ledger
   to replace a lost one. Existing occupied or nonzero histories have no
   automatic migration. Keep old workers stopped throughout cutover.
2. Install the [site-only CRD and inert Role templates](../../config/site/commissioning-journal/kustomization.yaml)
   in the member cluster, not the coordination hub. Do not prune journals,
   roll back etcd/ledger independently, attach a handoff ownerReference, or put
   individual Devices, credentials or inputs in Git. Provide a separate site
   owner identity with journal `create` and status `update` in this namespace.
3. Run `fleet-member-enroll -initialize-site-journal /private/site-owner.kubeconfig -ledger /owner/enrollments -journal /owner/reviewed-source < decision.json`.
   The [reviewed source and decision](member-enrollment.md) must already match.
   Under owner transition and source locks, this creates (never adopts) the
   journal, initializes its status with the creation receipt, then publishes the
   pinned UID with the decision. A partial creation, stale decision, existing
   enrollment or colliding object requires owner review, not delete-and-retry.
4. Materialize the templates as *runtime*, exact-resource-name grants: replace
   `unassigned` with the derived journal name and bind only the worker/observer
   service account for that Device. No list, create, patch-spec or delete grant
   is needed by either. Never reuse the initializer's identity for a worker.

## Recovery and remaining files

An abrupt worker death leaves its claim intact, even if it died just before
sending the reboot. A replacement refuses the assignment before opening the
BMC connection. A pending intent, a held claim (including one with only Done
steps), or a finished unknown outcome blocks ordinary newer admissions. No
timeout permits takeover. Missing/replaced journals, missing results and
unknown actions do not establish readiness.

A worker finishes its claim after storing a result, including OutcomeUnknown;
it does not complete uncertain steps. Cancellation, a failed outbox write or
an unconfirmed completion leaves no authorization to resend. The same status
update that closes the commissioning claim records the SHA-256 of the complete
JSON-encoded site result, keyed by the exact assignment digest (which includes
the fence). The observer checks the outbox against that immutable receipt even
after another assignment advances the fence. Neither a recovery nor an owner
review certifies the earlier result. A delayed, finished OutcomeUnknown remains
deliverable as unknown; a missing receipt or altered result is not deliverable.
Older results without receipts are not backfilled from outbox files. A legacy
finished commissioning assignment without its own receipt requires reviewed
recovery even if every step is Done. Duplicate fields anywhere in the owner's
review, including the archived status, invalidate it. Each journal
retains up to 1,024 commissioning receipts. At that limit new commissioning is
refused before effects; recovery remains available. Do not clear receipts or
recreate the journal to reclaim space.
Recovery stages the exact digest under its claim, then publishes the stopped
fence and finishes the claim together. Both writes use the assignment deadline.
A lost response is not a receipt: only a fresh read of the committed final
state can establish that the write actually took effect.

### Recover a held or unknown execution without editing status

1. Freeze commissioning. Use the normal authorized, higher-fence `DeviceRecovery`
   handoff (Resolve to None, same custody incarnation). Do not edit, delete, or
   reinitialize the journal. Independently fence **all** former execution paths
   and verify the hardware has drained or completed any accepted request,
   including queued BMC jobs and boot actions. Record the evidence in the site
   incident log. A Pod deletion, revoked credential, idle process or a stopped
   reporting heartbeat alone proves neither condition. If either is uncertain,
   do not approve recovery. Nothing here decides the original effect succeeded.
2. With the site owner identity, read the pinned journal and exact authorized
   recovery assignment. In the owner ledger's `quiescence/` directory atomically
   publish `<recovery-assignment-digest>.json` with these fields:
   `journalUID` and `resourceVersion` (strings copied from metadata), `status`
   (the complete unmodified prior status object), `recoveryDigest` (lowercase
   SHA-256 of the exact assignment JSON, not the input digest),
   `executorAndEffectsQuiescent: true`, and `evidence` (independent audit
   reference). Preserve this decision and prior status in the owner's durable
   audit history, including superseded revisions. Only the owner may write it;
   workers mount it read-only. The member verifies the binding and archive,
   not the truth of the owner's hardware observations.
3. Redeliver **the recovery**, not the commissioning operation. Each worker holds
   a shared `flock` on the stable owner ledger directory inode for its whole
   execution. Takeover requires exclusive nonblocking access to that same inode,
   the exact reviewed journal revision and a successful status CAS. This covers
   a process paused after its last check but before a send. Other Devices sharing
   the ledger can delay recovery. Use a qualified shared filesystem with coherent
   directory `flock` across every worker; never use per-Pod copies, inode swaps,
   split-brain mounts or mixed old/new executors. Before upgrade, fence old
   workers and install the matching CRD. If lock coherence cannot be established,
   this recovery mode is unsupported. On a changed revision review again, not
   just by substituting the new version number.
4. Wait for the independently observed finished recovery digest and stopped
   fence. The recovery retains prior steps verbatim and the review hash; a
   later ordinary operation can start a fresh current journal. The archived
   owner review, not a fabricated Done step, preserves the old uncertainty.

The CRD rejects ordinary API updates that clear initialized status, remove or
rename same-fence steps, rewrite their identity or payload, or advance ordinary
work past an unresolved intent. These checks compare adjacent API revisions, not hardware
history. They do not detect restoring an older etcd snapshot with the same
object UID, rollback of the owner ledger or outbox, or fabricated forward
progress by a privileged writer. Suspected rollback requires freezing work,
fencing old executors, and reconciling independent owner and hardware evidence
before re-enablement; a matching UID and a successful GET do not suffice.

The journal needs no node-local PV. `FLEET_SITE_STATE` still must be an
owner-only directory for boot records, preflight evidence and the final result
outbox. Results must survive and be visible to the observer for delivery;
boot-serving processes need consistent boot admissions, assets and delivery
logs. An isolated `emptyDir` does **not** provide these services. The owner
ledger and its stable publication lock must be shared with the member and
protected from rollback; credentials, receipt-reader PKI and boot assets
remain independently supplied. A deployment must integrate a boot server that
checks the current Kubernetes fence; a legacy reader of filesystem `state.json`
is not such a server. No storage, dispatcher or hardware qualification is
provided by installing the CRD.

Offline verification: `go test -race ./internal/site/... ./internal/coordination ./cmd/fleet-multiplane ./cmd/fleet-member-enroll`.
With `KUBEBUILDER_ASSETS` set to a local envtest binary directory,
`go test -race -count=1 ./internal/site ./cmd/fleet-multiplane -run '^TestJournal'`
tests status conflicts and rollback rejection, and exercises initializer,
worker, and observer identities against a disposable API server with RBAC.
The commissioning send and evidence are synthetic; this does not test hardware
or Karmada reflection.
