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

For `RunningHostSSH`, an outstanding `ssh-burnin` intent proves **which step**
the worker claimed, not **which host or Secret** the site owner authorized.
On this implementation, losing the owner decision stops dispatch, credential
reviews and already-selected workers. Neither the journal's own UID nor its
worker-writable status can replace an independently retained incarnation pin.
The optional `DeviceCommissioningPlanApproval.spec.runningHostSSH` is an
owner binding, not plan qualification or permission to launch. Setting it
requires both approval creation permission and authenticated membership in
`fleet.datumapis.com:running-host-owner:<provider-project>:<cell>`; the
identity provider must reserve those groups for physical site owners. The
standalone profile rejects bindings. Deploy owner admission before serving
the schema; never trust records created while the owner gate was absent.
The owner independently attests the Device, BMC and SSH targets, pins, exact
Secret references, and the existing journal UID and immutable binding ID.
No private key or password is stored in the approval. Deleting it revokes
its binding; recreating the same name does not restore the old approval UID.

The provider-side reader checks the current plan and Device and scans bound
approvals across its supplied provider scope for conflicts. Its inputs must
come from a retained admitted assignment and a trusted, complete scope of
uncached provider readers, not worker parameters. These reads are not an
atomic cross-project uniqueness or revocation barrier. For new physical
`RunningHostSSH` admissions, the coordinator requires the matching approval
and retains its UID, cell, journal UID and immutable binding ID in custody.
The exact handoff carries those pins. A worker can inspect that journal
without a ledger or provider credentials, but cannot claim it or send effects.
This inspection is not proof that the approval remains live. The optional
issuer mode `-exclusive-provider-kubeconfig` (mutually exclusive with
`-ledger`) is for one provider project that exclusively owns all physical
identities and credentials in this cell. Set `-bmc-credential-namespace` on the
dispatcher to the dedicated site credential namespace. An approval cannot
select a different namespace or reuse another Device's Secret name there.
Never mix legacy enrollments or
other provider projects into that scope. The credential template belongs
only on the issuer, never on the worker. Provider permissions are GET Device,
custody and commissioning, LIST plans, and GET/LIST approvals. No Secret
read or provider writes are necessary for the issuer. The issuer reconstructs
the active assignment before issuing a launch account and on each review.
The only allowed request is a named SSH Secret GET for the exact authenticated
worker Pod with outstanding `ssh-burnin` intent in the pinned journal. It
does not authorize Redfish, itself fetch a Secret, or verify Secret bytes.
Disable webhook decision caching and enforce the Pod and Secret lifecycle
restrictions in [member dispatch](member-dispatch.md).
Do not deploy this intermediate slice for an active commissioning service:
new physical running-host assignments will not execute. Drain old workers
and issuers first; older binaries do not understand the new pins.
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
