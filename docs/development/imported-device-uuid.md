# Completing a serial-only Device identity

Stock installations reject all identity updates. An **optional** provider admission path allows a single change: add the freshly discovered `spec.identity.systemUUID` to the same serial-only Device. This is an ordinary Kubernetes PATCH, not a controller or a hardware operation. It does not register capacity, alter custody or initiate provisioning. [Capacity registration](inventory-capacity-registration.md) remains a separate decision.

## Before enabling writes

Deploy the optional [guard package](../../config/components/device-uuid-completion/kustomization.yaml) to the trusted root from the same Fleet release as registration. The deployment supplies the webhook CA, client credentials and a namespaced binding to the reader Role. Compose the [permission component](../../config/components/device-uuid-permission/kustomization.yaml) with the Milo root configuration to register `completeuuid` without granting it. Neither package installs the Device identity transition.

The atomic lock is a ConfigMap **created**, never applied or reassigned, at `fleet-uuid-reservations/<canonical UUID>` in **one trusted root API**, shared by every provider project and registration replica. Admit only the Device incarnation named in the lock. An ordinary UUID-bearing CREATE cannot yet be bound to a persisted Device UID and is always denied. New identified devices in this mode must start serial-only and complete from discovery; UUID-only imports are not supported. Existing UUID-bearing Devices remain usable without modifying them.

1. Verify that a serial-only importer reconciliation preserves an enriched Device's UID and UUID. Confirm the root API serves core ConfigMaps and validating admission policies. Require a complete, identical sorted `--provider-projects` scope, the same root store, authenticated Milo project routing, trusted discovery-only status writers, and uncached reads across every provider namespace. **Do not activate** on an unverified topology, a partial restore, or a plane allowing direct writes that bypass admission.
2. On that root API create a dedicated `fleet-uuid-reservations` namespace; install the [append-only ledger policy and binding](../../config/components/device-uuid-completion/ledger.yaml). Verify immutable CREATE works and DELETE/UPDATE do not. Restrict the namespace, policy, bindings and control-plane administration. Only the reservation steward needs `create,get` on these ConfigMaps; grant the registration root identity `get` only. Neither Device writers nor importers need ledger writes. Never remove entries, even after Device deletion. Protect the namespace against deletion and back up the ledger with inventory.
3. Leave the stock CRD in place. Quiesce Device writers and drain in-flight writes across **all** serving planes. Install the [fail-closed webhook](../../config/components/device-uuid-completion/webhook.yaml) with the correct serving CA and API-server client credentials on each. Verify a server-side dry-run UUID-bearing CREATE is denied on each route/replica, including outside `default`, and fails closed when the service is unreachable. Serial-only CREATE and ordinary non-identity updates must still work. Keep the guard active throughout migration.
4. Audit all existing Devices across the complete scope, including retired Devices. Resolve duplicate identities before proceeding; create permanent reservations for existing canonical UUIDs, bound to their current project and Device UIDs. Stop on a conflicting reservation. Never infer missing observations from an anonymous BMC service-root response. Only after the audit, webhook checks, and importer verification, apply the [tested JSON Patch](../../config/components/device-uuid-completion/transition.json) to `devices.fleet.datumapis.com` with `kubectl patch crd devices.fleet.datumapis.com --type=json --patch-file=config/components/device-uuid-completion/transition.json` on the appropriate serving planes. The patch tests the previous rule before replacing it. No default overlay includes these changes.
5. Independently authorize the named operator for `patch` and the custom verb `completeuuid` on `fleet.datumapis.com` resource `devices`, restricted to the Device name in provider namespace `default`. The webhook evaluates a SubjectAccessReview with the routed caller's identity. Do not grant wildcard verbs or status/ledger writes to the completion operator. Resume compatible writers only after verifying the guards. For scope/authority changes, repeat this migration under a freeze; do not silently shrink the scope or replace existing reservations.

## Reserve and complete

Read the **server-owned** Device in the target project. `go run ./cmd/fleet-uuid-preflight < device.json` checks a snapshot, but is not proof or authority. Admission re-reads the current Device and expects the latest attempt to have observed one matching system on the current endpoint within 15 minutes, with current discovery conditions. The new UUID must match that evidence. A duplicate hardware alias anywhere in the configured scope blocks completion, including one on a retired Device.

As the trusted steward, create the following record in the root API using `kubectl create -f`, substituting actual server identities (all values below are synthetic). `projects` is the sorted comma-joined registration scope. A concurrent CREATE for the same UUID loses atomically, even for different projects and webhook replicas. On `AlreadyExists` or a lost response, GET and compare the entire immutable binding; never overwrite it.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  namespace: fleet-uuid-reservations
  name: aaaa1000-0000-4000-8000-000000000001
immutable: true
data:
  authority: example-authority
  projects: example-provider
  projectUID: example-project-uid
  deviceName: example-device
  deviceUID: example-device-uid
  claimName: example-claim
```

As the authorized operator, use the target provider context, not the root context. Send only the pinned identity change:

```sh
kubectl -n default patch devices.fleet.datumapis.com example-device --type=json -p='[
  {"op":"test","path":"/metadata/uid","value":"example-device-uid"},
  {"op":"test","path":"/metadata/resourceVersion","value":"123"},
  {"op":"test","path":"/spec/claimRef/name","value":"example-claim"},
  {"op":"add","path":"/spec/identity/systemUUID","value":"aaaa1000-0000-4000-8000-000000000001"}
]'
```

After timeout, conflict or denial, **retain the reservation**. Read the authoritative Device again. The same UID with the reserved UUID confirms completion; an unchanged serial-only Device requires fresh evidence and a newly pinned retry. A different UID, conflicting UUID or missing Device is not success. Never transfer the UUID or recreate the Device as a workaround.

**Rollback:** freeze and drain writers, restore the stock immutable CRD rule everywhere and verify it rejects completion before removing Device admission. Retain the ledger and its protection. Before re-enabling, repeat the complete inventory audit and import all intervening UUID-bearing creates. An unprotected or divergent store is not a valid ledger.
