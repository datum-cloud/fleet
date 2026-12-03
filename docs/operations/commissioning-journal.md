# Physical commissioning restart journal

> Unknown outcomes, recovery holds, `DeviceRecovery` and custody rebuild are
> removed for now. A passed deadline, invalid evidence or a lost result ends
> the operation `Failed` and frees the Device. See [Device
> custody](../development/device-custody.md#failed-operations). Passages
> below that describe the removed behaviour, and the harness phases that
> exercise it, are out of date until the harness is updated.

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

For `RunningHostSSH`, an outstanding `ssh-burnin` intent proves **which step**
the worker claimed, not **which host or Secret** the site owner authorized.
On this implementation, losing the owner decision stops dispatch, credential
reviews and already-selected workers. Neither the journal's own UID nor its
worker-writable status can replace an independently retained incarnation pin.
For physical `RunningHostSSH`, the provider operation names the current plan's
API-assigned UID, generation and whole-spec digest and carries its exact content.
A provider approval is neither required nor a source of host or credential authority.
The physical observer reads the immutable site-owned singleton described in the
[credential authority cutover](credential-authority.md). Its fresh fence report
binds the routed project, Device incarnation, journal, authority UID and full
non-secret host binding. Custody retains these pins before admitting the handoff.
The issuer rechecks the current Device, immutable plan, active custody, singleton
UID and entire binding, journal and live Secret UIDs before granting access. A
same-name replacement is not the original authority. A missing or stale report
cannot authorize a new admission. Drain old approval-bound SSH work before upgrade;
do not translate a retained handoff or reset a journal. Legacy commissioning
continues to use its existing plan reference and credential path.
The named BMC Secret review
requires a claim; the named SSH Secret review requires an outstanding SSH
intent. Disable webhook decision caching and enforce the Pod and Secret
lifecycle restrictions in [member dispatch](member-dispatch.md).
Publication and journal admission must order against revocation and conflicting
bindings (including any legacy authority in the same physical scope). The
worker must check the returned Secret UID and key pin before use.
It must leave uncertain recoveries held unless prior executors and effects
are independently confirmed quiescent. Evidence records and the result outbox
serve a separate purpose: retain them for the observer; do not use either as
enrollment authority or retry an effect to regenerate missing evidence.

## Enable from reviewed, never-used filesystem history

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

## Bootstrap a genuinely never-enrolled Device

Use this separate owner command only when independent records establish that
the hardware has **never** been enrolled, allocated or admitted for work. A
missing file or a zero fence is not evidence of first use. If a disk, ledger,
journal, cluster or its history was lost, restored or replaced, stop here.

1. Freeze provider admissions, allocation, delivery, all former site writers
   and other access to this hardware through publication. Verify idle hardware,
   no queued effects, and exclusive custody independently. Check prior names,
   sites, audit history and storage, not just the currently visible objects.
   Use the existing durable owner ledger and authoritative site state root;
   never point to fresh storage as a way to pass the checks.
2. Use the same [private owner decision](member-enrollment.md), binding project,
   cell, namespace/name, Device UID, BMC target, approved pin, credential UID
   and any gateway. Omit `reviewedJournalSHA256` and `journalUID`. Add this
   `firstUse` object (synthetic values; replace all references from your review):

   ```json
   {"exclusiveIdleFirstUse":true,"evidence":"owner-audit:example-01","deviceResourceVersion":"137","custodyUID":"example-custody-uid","custodyResourceVersion":"142"}
   ```

   Retain the complete decision in independent owner records. Verify the Fleet
   kubeconfig targets that provider project and the site kubeconfig that cell.
   Grant the Fleet reader GET on the Device and DeviceCustody, and LIST in the
   Device namespace on MachineAllocations and all registered operation kinds.
   Use the site initializer grants in step 2 of the reviewed-history path.
3. Run once:

   ```sh
   fleet-member-enroll -bootstrap-site-journal /private/site-owner.kubeconfig \
     -fleet-kubeconfig /private/provider-reader.kubeconfig \
     -ledger /owner/enrollments -journal /retained/site < first-use.json
   ```

   To select an existing Secret instead of using a derived name, add
   `-discover-credentials-in site-credentials` to this command. In this mode
   omit `credentialNamespace`, `credentialName`, and `credentialUID` from the
   decision; keep `approvedPin` from an independent owner review. Only the
   owner initializer lists Secret metadata in that namespace. Exactly one
   non-deleting Secret must have `fleet.datumapis.com/bmc-credential=true`
   and `fleet.datumapis.com/device-project`, `fleet.datumapis.com/device-namespace`,
   and `fleet.datumapis.com/device-name` annotations matching the decision.
   The initializer gets that Secret by exact name and checks its UID,
   annotations, credential format, and TLS pin before and after journal
   initialization. It retains namespace/name/UID and approved pin, never the
   password. Identical passwords do not associate two devices. Include Secret
   writers in the freeze: discovery is not an atomic reservation.

   Kubernetes Secret list permission can expose Secret contents even though
   this client requests metadata. Keep this authority with the site owner,
   never a worker. A commissioning worker needs only GET on the retained name;
   replacement with a new UID is refused, not rediscovered. Recovery gets no
   Secret authority. No grants are created by enrollment.

   This requires a matching active Device (including endpoint and system UUID),
   a pristine **Unverified / None** custody at fence zero and no matching
   operations or allocations, even terminal ones. The site Device directory
   must not exist. Under the owner transition lock the tool records the exact
   pending decision, creates rather than adopts the Kubernetes journal, pins
   its UID and initializes its zero-fence status. It rechecks Fleet before
   publishing the ledger. These reads are not a cross-cluster transaction and
   do not replace the freeze. No filesystem journal is made and no hardware
   operation, custody verification or dispatch occurs. Grant workers only the
   exact-name permissions described above after verifying publication.
4. A replay is refused. On an error, keep work frozen. Preserve
   `first-use-pending.json`, the journal (including UID/status), owner decision
   and ledger, and reconcile against independent evidence. The pending record
   blocks **all new enrollments in this ledger**, not existing workers. It can
   coexist with a published decision after an interruption. Do not remove it,
   delete the journal, repair status or switch modes to retry. There is no
   automatic recovery or adoption for an interrupted bootstrap.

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

### Reserve a missing journal after simulator-only delivery

This is a **blocking cutover step**, not a stopped-fence report or a way to
resume commissioning. Use it only if the coordinator has positive fence
history, the member journal is absent, and independent deployment, routing and
credential evidence establishes that the recipient could not do physical work.
Keep the original Device, custody, operations, assignments and outcomes. Freeze
all delivery and issuers before taking the snapshots; an idle simulator says
nothing about separate manual, SSH, BMC, boot or queued actions.

The site owner can reserve the canonical journal name with a **create only**
under the updated [journal CRD](../../config/site/commissioning-journal/crd.yaml).
Use strict server field validation; an older schema must not prune the cutover
field. Require a fresh authoritative NotFound (not a read failure), protect the
namespace and object from deletion, and keep ordinary initializers disabled.
The following shows the request shape with synthetic values. The name is
`device-` followed by the two 32-character halves of the SHA-256 of the exact
Device UID bytes, joined by a period. Copy the custody revision and positive
fence from the frozen provider; hash the exact retained transfer document bytes.

```yaml
apiVersion: coordination.fleet.datumapis.com/v1alpha1
kind: DeviceCommissioningJournal
metadata:
  namespace: fleet-coordination
  name: device-b423a09e78386f08ac5dd9c99624bad1.9d5ba2444372f1ec184e7300eb42f845
spec:
  deviceUID: example-device-uid
  simulatorCutover:
    custodyUID: example-custody-uid
    custodyResourceVersion: "85"
    coordinatorFence: 3
    transferSHA256: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
```

Read back the **new** server UID, resource version, exact immutable spec and
absence of status. Retain the receipt in the existing incident record. If the
name exists or a write is uncertain, inspect it; never replace it, infer a
prior UID, or use first-use enrollment. The initializer cannot write reservation
status. Its fence is provider history, not evidence that
the site saw or stopped that fence.

### Admit and confirm a custody recovery against a reservation

This route admits only a new staff `DeviceRecovery` resolving **Unverified / None**
custody to None. Custody must be idle, with the exact reserved UID, resource
version and fence, and without a recovery hold. Do not change custody to fit
these prerequisites. Deploy matching observer, coordinator and transport code
before enabling this route: older readers do not recognize restricted reports.

1. Keep all physical execution paths frozen. Independently verify simulator-only
   delivery, terminal physical operations (including queued resets and persistent
   boot overrides), and exclusive access to the verified hardware, host keys and
   rotated credentials across every alias. Stop if any conclusion is uncertain.
   In the [site-owned immutable authority](credential-authority.md), publish the
   reviewed binding pinned to the new reservation's UID plus these string data
   keys: `cutoverDecision: simulator-only-exclusive-and-drained-v1`,
   `cutoverTransferSHA256` (matching the reservation), and independent audit
   references `simulatorOnlyEvidence`, `terminalPhysicalEffectsEvidence`,
   `exclusiveExecutionEvidence`. The owner attests to those facts; Fleet does
   not inspect the underlying hardware or audit archive. This is an initial
   create, not an update or replacement of an existing authority.
2. Protect both named ConfigMaps against creation by nonowners, deletion,
   replacement and namespace recreation. Give the observer named GET only.
   There must be no provider, worker or automated publisher with those writes.
   Observe the new route before requesting Resolve. The scoped report retains
   the predecessor fence but reports no stopped work. It cannot verify rebuilt
   custody, qualify commissioning, or settle another action. Submit the normal
   authorized, generated-name Resolve-to-None request; admission uses the
   existing conditional custody write, at the reserved fence plus one.
3. Independently compare the live provider admission and delivered site handoff
   (project, cell, Device, operation and custody UIDs, route, fence, deadline,
   reservation and exact inputs). Confirm prior execution is still excluded and
   no accepted work is outstanding. Only then create an immutable, ownerless
   core/v1 ConfigMap `fleet-simulator-cutover-receipt` in `fleet-coordination`.
   Its string data keys are `decision: confirm-resolve-to-none-v1`, `authorityUID`,
   `journalUID`, `custodyUID`, `transferSHA256`, `fence` (the admitted decimal
   fence), `assignmentDigest` (lowercase SHA-256 of the exact delivered
   `spec.assignmentJSON` bytes, not the operation input digest) and
   `confirmationEvidence` (independent audit reference). AlreadyExists or an
   uncertain write requires readback, never replacement. Wrong receipts cannot
   settle the operation. A missing receipt does not confirm a stop.
4. The normal coordinator applies Resolve only after the current route returns
   the exact admission digest and scope before its deadline. This changes
   **custody**, not the predecessor outcome or physical readiness. Recovery alone
   grants no execution. Do not delete the reservation or edit its status.

### Commission once after confirmed recovery

The site owner must independently review exclusive execution again after
settlement. Verify the exact receipt UID and assignment digest recorded in
the successful Resolve, the unchanged custody UID and current resource version,
and the desired normal RunningHostSSH request under the current targeted plan.
Create the immutable ownerless `fleet-simulator-cutover-execution` ConfigMap
in the same protected namespace. Its string keys are `decision`
(`run-next-commissioning-v1`), `receiptUID`, `authorityUID`, `journalUID`,
`recoveryDigest`, `settledRevision` (custody resource version after settlement),
`fence` (the next decimal fence), `inputDigest` (the exact commissioning spec
digest, with `sha256:` prefix), and `expiresAt` (RFC3339, at most one hour
after API creation). The observer and credential issuer need named GET on
both decision ConfigMaps; neither should be able to publish or replace them.

After the grant is reflected, submit the normal generated-name request. The
issuer still checks the admitted assignment, current authority and credential
incarnations. The first worker records its claim and recovery lineage together
in a conditional status write. A finished or uncertain claim does not reopen
the reservation. This grants one commissioning, not reusable authority for
later operations. An expired grant, changed revision, recreated receipt or
unresolved evidence requires review; never replace records to retry.

With `KUBEBUILDER_ASSETS` pointing to local envtest binaries, run
`go test -race -count=1 ./internal/coordination -run '^TestSimulatorCutoverRoundTrip$'`
for recovery, normal admission, competing first claims and replay rejection.
`go test -race -count=1 ./internal/site/redfishwork -run '^TestApprovalWorkerBurnInAndRestart$/after-settled-recovery'`
exercises the ordinary Pod/credential checks and worker against synthetic SSH
and Redfish peers starting from an admitted successor. Neither test qualifies
hardware or deploys a controller.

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
