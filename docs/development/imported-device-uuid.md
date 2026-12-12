# Completing a serial-only Device identity

Device identity is immutable with one exception: a Device recorded with a serial and no system UUID may add the UUID once, and only the UUID that BMC discovery currently reports for that serial. The Device schema enforces this, so no CRD patch, webhook or extra grant is needed. Completion does not contact hardware, register [capacity](inventory-capacity-registration.md), or change custody.

## What the schema accepts

An update that adds `spec.identity.systemUUID` is accepted only when all of these hold:

- the Device is `Active` before and after the update;
- the stored Device has no UUID and has a real serial, not blank or a placeholder such as `unknown`, `default string` or `to be filled by o.e.m.`, and the update changes no other identity field and not `spec.bmc.endpoint`;
- the stored status, written only by [BMC discovery](../operations/bmc-discovery.md) through the status subresource, shows that the latest discovery attempt read inventory at the current endpoint;
- that inventory holds exactly one System, its serial number equals the recorded serial, and its UUID is the one being added;
- `Authenticated`, `Discovered`, `IdentityMatched` and `PublicKeyUnique` are all `True`;
- the UUID is not all zeros or all `f`.

Status sent with the update is ignored, so a writer cannot supply its own evidence. Clearing or replacing a recorded UUID is refused.

The schema cannot see the clock, the Device's generation, or other Devices. It does not bound the age of the observation, and it does not refuse a UUID another Device already records. Capacity registration repeats the duplicate check across the provider scope before a Device leaves `Disabled`, so a duplicate blocks capacity rather than reaching it.

## Complete and verify

The inventory source, an operator or an importer with `patch` on the Device, adds the observed UUID. `go run ./cmd/fleet-uuid-preflight < device.json` checks snapshot evidence first. In the target provider context:

```sh
kubectl -n default patch devices.fleet.datumapis.com example-device --type=json -p='[
  {"op":"test","path":"/metadata/uid","value":"example-device-uid"},
  {"op":"add","path":"/spec/identity/systemUUID","value":"aaaa1000-0000-4000-8000-000000000001"}
]'
```

An importer applies under its own field manager and must not force ownership. Read the Device back: the same UID with the reviewed UUID confirms completion. Never transfer the UUID or recreate a Device to bypass a refusal.

**A wrong UUID cannot be corrected.** The schema refuses to clear or replace a recorded UUID. The risk is a system board swapped under the same serial and endpoint: until the next discovery pass, status still reports the old board's UUID and the schema accepts it. After a board swap, wait for a new discovery pass before completing. If a wrong UUID is recorded, delete the Device and create a new one with the correct identity against the same claim.

## Upgrading from the CRD transition patch

Earlier bundles shipped `config/components/device-uuid-completion/transition.json`. Remove the transition patch before taking this bundle. Its JSON6902 `test` expects the old identity rule at `x-kubernetes-validations/1/rule`, which this bundle no longer has, so a Kustomize or Flux build that still composes the patch fails.

## Optional stricter admission

The [fail-closed webhook](../../config/components/device-uuid-completion/webhook.yaml) adds what the schema cannot check: a named `completeuuid` permission on the Device, an observation no older than 15 minutes, matching UID, resourceVersion and claim, and a duplicate scan across the provider scope. It also refuses UUID-bearing CREATE, so UUID-only imports are not supported while it is installed. Compose the [permission component](../../config/components/device-uuid-permission/kustomization.yaml) with the Milo root configuration and grant `patch` and `completeuuid` on the named Device. No default overlay installs either.

**Concurrency limit:** the webhook's duplicate scan checks recorded identities, not pending writes. Two concurrent completions on different Devices can both pass before either UUID is visible. Serialize potentially conflicting identity writes across the provider scope.

**Upgrading from reservations:** before deploying or reconciling the new manifests, exclude the old namespace, its ConfigMaps and their protection policies/bindings from GitOps pruning; preserve their backups. Review the prior records for conflicts. The new binary neither reads nor migrates them. Remove obsolete reader grants separately once old replicas are drained. Do not delete records or disable their protection as part of this upgrade.

**Removing the webhook** removes its UUID-bearing create guard and the extra checks above; the schema rule stays.
