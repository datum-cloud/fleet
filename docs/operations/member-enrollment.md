# Commissioning member enrollment

The [physical route](site-execution.md) delivers custody work, not enrollment.
Neither inventory registration, discovery, nor a handoff authorizes first contact.
No controller decides initial site ownership. For the current physical member see
[site-local commissioning journal rollout](commissioning-journal.md). The
filesystem-only enrollment below is the legacy path, not a fallback for this member:

```sh
fleet-member-enroll -ledger /owner/enrollments -journal /retained/site < decision.json
```

Example decision (synthetic; no credential material):

```json
{"binding":{"providerProject":"provider-example","cell":"cell-a","device":"assets/server-a","deviceUID":"device-uid-a"},"target":{"device":"assets/server-a","endpoint":"https://192.0.2.1:443","systemID":"System.1","systemUUID":"00000000-0000-4000-8000-000000000001"},"credentialNamespace":"site-credentials","credentialUID":"secret-uid-a","approvedPin":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","reviewedJournalSHA256":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}
```

For a member reached through an existing TCP forwarder, the owner may add
`"tcpGateway":"gateway.example:8443"` to the private decision. Only the TCP
destination changes: the commissioning worker and boot observer still use the
enrolled HTTPS origin, approved public key, System ID and UUID. The gateway
must forward TLS unchanged. There is no direct retry if the gateway fails.
Omitting the field keeps direct dialing and existing retained decision digests.
Changing it changes the decision digest; editing the ledger alone cannot authorize
the new route. Do not put the gateway in a Device, assignment or GitOps manifest.
Fleet neither provisions the forwarder nor gives it a credential.

The digest covers the exact existing `state.json` bytes. The owner independently
verifies project, cell, Device incarnation, hardware, pin, Secret UID, previous
custody and exclusive access. Provision the owner-only ledger directory and its
`confirmed.json` (`[]`) **once**, on durable storage outside the journal mount.
Write access to this directory is owner authority. The member receives it
read-only; never grant workers an alternate writable path, or mount another
site's volumes. Retain the ledger and journal together; prohibit rollbacks.
Both selection and confirmation reject equal or nested storage roots, including
symlink aliases, before writing anything. Keep mount topology and directory
ancestors under trusted control; path checks do not enforce mount policy.

All owner edits (including removal and replacement) must serialize on
`transition.lock` before reading the ledger and take `owner.lock` exclusively
across atomic ledger publication. Both are stable lock files: do not unlink,
replace, or use a file mount for either lock or the ledger JSON. Confirmation
takes the transition lock, device run lock and journal state lock in that order;
it releases the state lock before taking the publication lock. No writer may
wait for a device lock while holding the publication lock.

Commissioning and Resolve admission take the device state lock first, then
open the existing publication lock read-only and take a shared lock. They
read the current decision under both locks, match its digest to the retained
binding and check the assignment snapshot. The publication lock stays held
through the journal commit, including on an identical admission retry. Thus
an owner edit can finish while admission is waiting for the state lock, but
cannot change the decision between the locked check and commit. This orders
admission against publication; removal does not cancel already admitted work.
Fence-only recovery checks cancellation and the assignment deadline under both
locks. A recovery that expires while waiting does not change the journal.

Confirmation requires a matching existing
binding and settled fences, rejects unknown or active operation history and
colliding identities, then stamps the decision digest without resetting fences.
Only after that does it atomically publish the ledger. A crash between writes
leaves the device unavailable: reconcile from owner evidence. Do not erase the
journal. An exact committed retry verifies its binding without rewriting it.

The commissioning binary takes `site-worker --cell CELL --handoff NAME` or
`site-observer --cell CELL --handoff NAME`. Both select from `FLEET_MEMBER_LEDGER`
under `FLEET_SITE_PROJECT` and `FLEET_COMMISSIONING_CELL`, then open the bound
site-local Kubernetes journal; `FLEET_SITE_STATE` now holds auxiliary records
and evidence, not its fence or restart authority. Before admission the observer can select by the
fence report's own name. Only the handoff name varies by invocation. Workers
use target-free site DHCP settings in `FLEET_REDFISH_ENROLLMENT`. A hardware
reader gets only the retained Secret name (the derived Device name for legacy
decisions without `credentialName`), checks annotations, Secret UID
and approved pin, and uses the enrolled endpoint and Redfish System. Recovery
to None needs no BMC credential. Confirmation does not dispatch work.
Selection is not a continuing grant: each member observer pass and worker
admission, including fence-only recovery, checks the exact decision against
the current ledger and bound journal. If the decision, seen or stopped fence,
or recovery proof changes during boot observation, no report is published
from that read; a subsequent pass must observe again.

Run the offline regression suites with `go test -race ./internal/site/... ./internal/coordination ./cmd/fleet-multiplane ./cmd/fleet-member-enroll`.

The [explicit first-use path](commissioning-journal.md#bootstrap-a-genuinely-never-enrolled-device)
is offline-tested for genuinely never-enrolled hardware. It does not recover missing history.

**Not deployed or qualified:** physical first-use rollout,
occupied-journal migration, automatic owner approval, a
deployed physical launcher and access enforcement (see the opt-in
[launch decision path](member-dispatch.md)), boot artifacts and receipt
services. Separate trusted site mounts, backup and access policy are rollout
prerequisites. Do not synthesize a zero fence to enable enrollment. Offline
tests run two synthetic Devices through the same worker path without a cluster
or hardware; they do not prove a working physical Deployment.

## Running-host SSH

Each enrolled device must have its own SSH host key. A cloned host key makes the two servers indistinguishable by their SSH pins, even if their addresses differ. Confirmation rejects the second device, and a conflicting retained ledger cannot authorize either device.

For a new Kubernetes journal enrollment, add `ssh` to the private owner decision before passing it to `fleet-member-enroll`. The fields are `endpoint` (canonical host:port), `hostFingerprint` (independently verified OpenSSH SHA256 host key), `secretNamespace` (`fleet-running-host-ssh`), `secretName`, `secretUID`, and `keyFingerprint` (OpenSSH SHA256 of the dedicated client public key). Verify both keys and the exact Device and Secret incarnations out of band. No private bytes belong in this decision. In the isolated SSH namespace provision a per-device `kubernetes.io/ssh-auth` Secret with `ssh-privatekey`; never add it to a BMC Secret or a discovery, observer, PXE, or worker mount. No static reader grants or Secret list/watch are permitted there.

The decision digest covers all SSH fields and is pinned by the immutable journal binding. Omitting SSH preserves old decision digests and authorizes no SSH access. The filesystem-only confirmation path cannot enable SSH. No in-place re-enrollment or key rotation for an existing journal is supplied: revoke and quiesce before changing credentials; do not reset or replace the journal to enable this mode. Deploy and verify the [online reviewer](member-dispatch.md) before issuing any worker credentials.
