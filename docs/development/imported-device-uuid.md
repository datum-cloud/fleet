# Completing a serial-only Device identity

Stock Device identity is immutable. The optional admission path permits an authorized operator to add a freshly observed UUID to an existing serial-only Device. It does not contact hardware, register [capacity](inventory-capacity-registration.md), or change custody.

## Enable admission

No per-Device deployment configuration is required. The webhook evaluates each request against the caller's effective permission and current project inventory.

1. Freeze conflicting Device writes and drain in-flight requests across all serving planes. Confirm every replica uses the same authority and complete provider scope, that no direct write route bypasses admission, and that the importer preserves an enriched Device's UID and UUID. Do not proceed on a partial restore or unverified topology.
2. Keep the stock identity rule in place while installing the [fail-closed webhook](../../config/components/device-uuid-completion/webhook.yaml) with the correct serving CA and authenticated API-server clients on every plane. Verify UUID-bearing CREATE is denied on every route, including outside `default`, and fails closed when the service is unavailable. Serial-only CREATE and ordinary non-identity updates should still work. UUID-only imports are not supported in this mode.
3. Audit all Devices, including retired ones, across the entire provider scope. Resolve conflicts before enabling writes. Compose the [permission component](../../config/components/device-uuid-permission/kustomization.yaml) with the Milo root configuration. Separately grant the operator `patch` and `completeuuid` on the **named** Device in `default`; neither status nor ConfigMap access is needed.
4. Only after verifying guards and rollout convergence, apply the [tested CRD transition](../../config/components/device-uuid-completion/transition.json) on the appropriate serving planes with `kubectl patch crd devices.fleet.datumapis.com --type=json --patch-file=config/components/device-uuid-completion/transition.json`. No default overlay enables the transition. Keep conflicting identity writers quiesced until completion is verified.

**Upgrading from reservations:** before deploying or reconciling the new manifests, exclude the old namespace, its ConfigMaps and their protection policies/bindings from GitOps pruning; preserve their backups. Review the prior records for conflicts. The new binary neither reads nor migrates them. Remove obsolete reader grants separately once old replicas are drained. Do not delete records or disable their protection as part of this upgrade.

## Complete and verify

Admission re-reads the live Device, requires current discovery conditions and an observation at its current endpoint within 15 minutes in which exactly one System reports the recorded serial and no other System reports its UUID, checks the caller's permission, and searches for duplicate identities. The old UID, resourceVersion and claim must match the live Device. Only the observed UUID may be added; clearing or replacing it is denied. `go run ./cmd/fleet-uuid-preflight < device.json` checks snapshot evidence but cannot authorize a write. In the target provider context:

```sh
kubectl -n default patch devices.fleet.datumapis.com example-device --type=json -p='[
  {"op":"test","path":"/metadata/uid","value":"example-device-uid"},
  {"op":"test","path":"/metadata/resourceVersion","value":"123"},
  {"op":"test","path":"/spec/claimRef/name","value":"example-claim"},
  {"op":"add","path":"/spec/identity/systemUUID","value":"aaaa1000-0000-4000-8000-000000000001"}
]'
```

After a timeout, conflict, or denial, read the authoritative Device again. Only the same UID with the reviewed UUID confirms completion; a serial-only Device requires fresh evidence and a newly pinned retry. Never transfer the UUID or recreate a Device to bypass denial.

**Concurrency limit:** without the [UUID completer](#complete-automatically), the duplicate scan checks recorded identities, not pending writes. Two concurrent completions on different Devices can both pass before either UUID is visible, even in the same project on the same webhook replica. A resourceVersion check protects only the targeted Device. Serialize potentially conflicting identity writes across the provider scope and verify the result before starting the next one. There is no reservation after deletion: a UUID is free again once its Device is gone, which is what lets a wrong one be corrected.

**Rollback:** freeze and drain writes, then restore and verify the stock immutable CRD rule on every plane before removing the webhook. Removing the webhook also removes its UUID-bearing create guard.

## Complete automatically

The UUID completer is a controller in `fleet-manager` that sends the same patch a person would. It is off by default. Admission still makes every decision in [Complete and verify](#complete-and-verify); the completer adds no authority.

It watches Devices in `default` that record no system UUID. When a status change brings evidence the admission check accepts, it patches only `spec.identity.systemUUID`, with the resourceVersion it read. It does not poll for evidence: an observation older than 15 minutes is left for the next discovery pass.

**What approving a BMC now means.** Where the completer runs, approving a BMC's TLS key also permits the system UUID that BMC reports to be recorded permanently, with no further review. See [Approving a pin](../operations/bmc-discovery.md#approving-a-pin).

### Turn it on

Do this after [Enable admission](#enable-admission) is complete and verified.

1. Create a Milo identity for the completer alone. Do not reuse the manager's, registration's or an importer's: admission refuses this identity every other Device change.
2. Set `--uuid-completer=<username>` on every `fleet-registration` replica. Admission then refuses completion by every other caller, `system:masters` included. Wait until no replica without the flag is serving.
3. Install the [completer webhook](../../config/components/device-uuid-completer-admission/webhook.yaml), with the same username in place of `replace-with-uuid-completer` in its match condition, and the serving CA and client credentials of the completion webhook. It sends admission every Device write by that username and nobody else's. Verify that a label change by the completer is refused before granting it anything.
4. Compose the [role](../../config/components/device-uuid-completer-role/role.yaml) and the [permission component](../../config/components/device-uuid-permission/kustomization.yaml) with the Milo root, and bind the role to the completer in the provider project. The grant covers every Device in the project. That is acceptable only because of step 3: without the webhook, `patch` reaches every mutable field.
5. Restrict who may impersonate the completer's username. Admission sees only the username, so anyone who can impersonate it can complete a UUID.
6. Start the manager with `--uuid-completer-kubeconfig=<path>` and `--uuid-completer-project=<provider project>`. A missing or malformed kubeconfig leaves only the completer off: the manager logs which kind of problem it is (`not found`, `parse`, `CA`, `client certificate` or `other`, never the contents), sets `fleet_device_uuid_completer_configured` to 0 and keeps running. Fix the file and restart the manager. Misused flags still stop the manager.

While `--uuid-completer` is set:

- **There is no manual fallback.** Nobody else can complete a UUID, whatever their permissions. To complete one by hand, first remove the flag from every registration replica.
- **An importer must keep recorded UUIDs.** A full update that omits a UUID already in the Device is an identity change and is refused. Patch, use server-side apply without the field, or send the recorded value back.

To turn it off, remove the manager flags, the role binding, the webhook and then `--uuid-completer`. Remove the flags before rolling back to a release that does not know them; an older binary exits on them.

### What admission refuses the completer

| Write by the completer | Result |
| --- | --- |
| `update` or `patch` of a Device other than adding the observed UUID | Refused, for any field: labels, annotations, finalizers, owner references and spec |
| Create (server-side apply included) and delete (collections included) | Refused |
| `devices/status` | Refused |
| `metadata.managedFields` in the same write as the UUID | Not compared. It records field ownership, not inventory |
| Reads | Not subject to admission |
| Any other kind | Not sent to this webhook |

The role therefore grants `get`, `list`, `watch`, `patch` and `completeuuid` on Devices and nothing else. The first three are what the watch needs.

### Limits

- **One at a time.** One worker in the elected manager completes one Device at a time, and admission searches for duplicates with uncached reads. A new leader, and any leader whose last write had no definite answer, writes nothing for one minute. Each request carries a 30-second deadline, so an earlier write has landed or failed by then.
- **Four an hour.** The completer stops after four UUIDs in an hour. This is a brake on mistakes, not a security boundary. While it runs it remembers its own writes. After a restart it recounts them from Device `managedFields`: an entry counts only if the Device has a UUID, and the entry is an update by `fleet-uuid-completer` that owns `f:systemUUID`, outside any subresource, dated at most a minute ahead. Anyone who can write Devices can still defeat the recount. Resetting `managedFields`, or deleting the Device, hides a completion, so more than four can be written in an hour that includes a restart. Writing to completed Devices under the completer's field manager name can make them count again and hold the limit for up to an hour each time. A Device that has to wait is completed after a later discovery pass.
- **Backoff.** After a refusal or a conflict, that Device waits 30 seconds, doubling to 15 minutes, whatever events arrive.

Not guaranteed:

- Run one completer for a provider scope. Two managers with different leases, or two completers for two projects, are not serialized against each other.
- Admission must be on every write route, and every registration replica must have the flag. During the rollout of the flag another caller can still race the completer.
- Leader election does not fence. An API server that finishes a request after its deadline plus the one-minute wait can still let two Devices take one UUID.

### Risks

- **Admission trusts Device status.** Whoever can write `devices/status` can cause a wrong UUID to be recorded, and the completer removes the person who might have noticed. Keep status writes to discovery alone.
- **A UUID is permanent.** Correcting one means retiring, deleting and recreating the Device.

### When a UUID does not appear

Discovery and completion do not compare identity the same way. Discovery ignores case and spacing in a serial, and accepts the System's SKU in its place. Completion needs the recorded serial to equal the System's serial exactly. A server can report more than one System, such as a GPU baseboard beside the host; completion takes the UUID of the one System with that serial. So every discovery condition can be True while completion refuses. The manager then logs the reason once, and again when it changes. It does not log an observation that is only too old: the next discovery pass replaces it.

### Metrics

The manager exports these when the completer flags are set. None carries a Device name or a UUID.

| Metric | Meaning |
| --- | --- |
| `fleet_device_uuid_completions_total` | UUIDs written, as confirmed by the API server |
| `fleet_device_uuid_completion_refusals_total{reason}` | Evaluations that confirmed no write: `evidence`, `rate_limit`, `duplicate`, `denied`, `conflict`, or `uncertain` when the write may have landed |
| `fleet_device_uuid_completer_configured` | 1 when the completer is set up, 0 when its kubeconfig could not be used. Alert on 0 |
| `fleet_device_uuid_completer_last_sync_timestamp_seconds` | When the leader last read Devices with the completer's credential, after its watch had first synced; checked every 30 seconds. It does not prove that the watch still delivers changes. 0 on a replica that does not lead, so use the maximum. Alert when it is more than a few minutes old |
| `fleet_device_system_uuid_mismatch` | Devices whose `IdentityMatched` condition is False with reason `SystemUUIDMismatch`, counted each minute by the leader. Retired Devices are not counted. Absent until the first count. If the watch stalls, the last count stays, and no metric shows that. Alert on any value above zero |
