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

Admission re-reads the live Device, requires current discovery conditions and one matching system observed at its current endpoint within 15 minutes, checks the caller's permission, and searches for duplicate identities. The old UID, resourceVersion and claim must match the live Device. Only the observed UUID may be added; clearing or replacing it is denied. `go run ./cmd/fleet-uuid-preflight < device.json` checks snapshot evidence but cannot authorize a write. In the target provider context:

```sh
kubectl -n default patch devices.fleet.datumapis.com example-device --type=json -p='[
  {"op":"test","path":"/metadata/uid","value":"example-device-uid"},
  {"op":"test","path":"/metadata/resourceVersion","value":"123"},
  {"op":"test","path":"/spec/claimRef/name","value":"example-claim"},
  {"op":"add","path":"/spec/identity/systemUUID","value":"aaaa1000-0000-4000-8000-000000000001"}
]'
```

After a timeout, conflict, or denial, read the authoritative Device again. Only the same UID with the reviewed UUID confirms completion; a serial-only Device requires fresh evidence and a newly pinned retry. Never transfer the UUID or recreate a Device to bypass denial.

**Concurrency limit:** the duplicate scan checks recorded identities, not pending writes. Two concurrent completions on different Devices can both pass before either UUID is visible, even in the same project on the same webhook replica. A resourceVersion check protects only the targeted Device. Serialize potentially conflicting identity writes across the provider scope and verify the result before starting the next one. There is no reservation after deletion.

**Rollback:** freeze and drain writes, then restore and verify the stock immutable CRD rule on every plane before removing the webhook. Removing the webhook also removes its UUID-bearing create guard.
