# BMC management sessions

[Implementation status](README.md) · [BMC session data path](bmc-session-datapath.md) ·
[Device management sessions](device-custody.md#device-management-sessions) ·
[Secure BMC access proposal](https://github.com/datum-cloud/fleet/pull/41)

A customer opens a short-lived Redfish session on the BMC of a Machine they
hold by creating a `MachineManagementSession` in their project. The Fleet
provider for Metal admits it and creates the matching `DeviceManagementSession`
in the provider project. It then copies the session's phase, deadline and
connection details back to the customer, and records the result when the
session ends.

**Status:** **implemented and verified end to end** in the
[standalone smoke](../operations/standalone-smoke.md#management-session): a
customer's connector opens a session, power cycles the simulated server, sets a
one-time network boot through standard Redfish, and loses access when the
Machine is deleted. The API, admission, status mirroring and the connector's
use of the API are also tested against a real API server. fleet-manager serves
sessions behind `--management-sessions`. No physical site has served one yet.

## The customer API

`MachineManagementSession` is a namespaced kind in `metal.datumapis.com`.

| Field | Meaning |
| --- | --- |
| `spec.machineRef.name` | The Machine in the same namespace. |
| `spec.profile` | `Observe`, `Power` or `Boot`. |
| `spec.clientPublicKey` | The connector's Ed25519 key, `ed25519:` and the standard base64 of its 32 bytes. |
| `spec.ttl` | How long the session may serve once admitted. Default 15 minutes, at least one minute, at most one hour. |
| `status.phase` | `Pending`, `Ready`, `Ending` or `Ended`. |
| `status.expiresAt` | When the session ends. |
| `status.connection` | The relay URLs, the route ID and the gateway certificate's SHA-256 pin. Set only while `Ready`. |
| `status.result` | The outcome (`Succeeded`, `Failed` or `Cancelled`), its reason and message, when it ended, and the commands the session sent. |
| `status.conditions` | `Ready`, with the reason the session is in its phase. |

The spec cannot change after create. It holds no object UID and no tenant
field: the session's namespace is its project. The status never names the
provider project, the Device, the site or the BMC, and its messages are fixed
text, never copied from the provider side.

## Profiles on the offering

A `MachineOffering`'s access policy lists the profiles its Machines allow in
`managementSessionProfiles`. `Power` and `Boot` also need `powerControl`, which
the CRD enforces. The published `MachineClass` carries the same list, and each
`MachineAllocation` pins the offering's access as it was accepted. A session's
profile must be allowed both by the accepted access and by the offering as it
is now, so a provider can withdraw a profile from existing Machines.

## Admission

The provider controller refuses a session, and ends it `Cancelled` at once,
when:

| Reason | Cause |
| --- | --- |
| `MachineNotFound` | The Machine does not exist. |
| `MachineNotAllocated` | The Machine holds no server, or is releasing it. |
| `SessionsUnsupported` | The Machine's server is allocation-only. |
| `ProfileNotOffered` | The offering does not allow the profile. |
| `SessionOpen` | The Machine has another session that has not ended. |

An admitted session's `DeviceManagementSession` is named
`<allocation>-session-<sequence>`, so two sessions created at once cannot both
take the next sequence. The operation carries labels with the customer
session's UID and the consumer project's UID; no spec holds either.

## Lifetime

1. **Pending.** The device operation waits for custody (`AwaitingAdmission`),
   then for the gateway to publish its connection (`AwaitingGateway`). A
   session not admitted within five minutes ends `Cancelled` with `Expired`.
2. **Ready.** The connection details are set and the customer's connector can
   reach the gateway. See [Where the connection comes from](#where-the-connection-comes-from).
3. **Ending.** The customer deleted the session, or the provider asked it to
   stop. The device operation is stopping.
4. **Ended.** The device operation finished. The result records the outcome
   and each command the site proved it sent.

Deleting a session ends it. A finalizer holds the object until the device
operation's result is recorded in the session's status, so the result is
written before the object goes. If the finalizer is removed by force, the
controller still stops the device operation it finds by label. Deleting the
Machine starts the release, which stops the session as well.

A session that ends leaves the Machine's power `Unknown` until discovery next
reads the server, since a session may have changed it.

## Where the connection comes from

A session's connection has two sources, and fleet-manager joins them each time
it reconciles the session:

| Field | Source |
| --- | --- |
| `relayURLs` | The relay endpoint that the site running the session reports for the Device, over the site API or the handoff. It is read when needed and never stored. |
| `routeID`, `gatewayPin` | `status.evidence.connection` on the `DeviceManagementSession`. The site's gateway publishes it as progress once the relay holds its route, and custody copies it to the operation's status. |

A session is `Ready` only while its operation runs, its status evidence holds a
connection, and the site reports a relay endpoint. Until then it stays
`Pending` with `AwaitingGateway`.

The connection counts only for the operation's current fence. Custody accepts
the site's progress only at that fence and writes it to the operation's status
together with the fence, so fleet-manager takes the fence from the same
status. It reads no connection from an operation that is stopping, since the
stopped worker's progress may carry the stop's fence instead.

fleet-manager watches
`DeviceManagementSession` in the provider project, so the customer's session
becomes `Ready` as soon as custody records the connection. Nothing polls. An
error reading the site's endpoint retries the session with backoff.

## Permissions

| Role | Grants |
| --- | --- |
| `metal.datumapis.com-viewer` | `list`, `get` and `watch` on sessions. |
| `metal.datumapis.com-session-operator` | The viewer, and `create` and `delete` on sessions. Opening a session needs this role. |
| `metal.datumapis.com-claimant` | Inherits the session operator, so a project that claims capacity can open sessions on its Machines. |
| `metal.datumapis.com-consumer` | Inherits the session operator. |
| `metal.datumapis.com-controller` | `update`, `patch` and `updateStatus` on sessions, for the Fleet provider for Metal. |

No customer role grants `update` or `patch`, so a customer cannot remove the
finalizer. The deploying repository must also bind
`fleet.datumapis.com-device-session-requester` to the Fleet provider for Metal
in the provider project, so it can create and stop device sessions.

## The connector

`datumctl metal bmc` creates the session, waits for it to be `Ready`, connects
and deletes the session when it exits. It finds the API in one of two ways:

- **As a datumctl plugin.** datumctl sets `DATUM_API_HOST`, `DATUM_PROJECT`,
  `DATUM_CREDENTIALS_HELPER` and `DATUM_SESSION`. The connector calls the
  project's control plane at
  `<host>/apis/resourcemanager.miloapis.com/v1alpha1/projects/<project>/control-plane`
  and gets a bearer token by running
  `$DATUM_CREDENTIALS_HELPER auth get-token [--session <session>]`.
- **With a kubeconfig.** `--kubeconfig <path>` and `--context <name>` select a
  kubeconfig that reaches the project control plane. Either flag takes
  precedence over the plugin environment.

The connector waits up to seven minutes for `Ready`, then gives up. A session
that ends first reports its result.

## Running it

```sh
fleet-manager --physical-customer-lifecycle --management-sessions ...
```

`--management-sessions` requires `--physical-customer-lifecycle` or
`--synthetic-staging`. In both modes the session controller reads relay
endpoints from the same site routing the custody coordinator delivers through.
Each serving site must run its session worker, which needs the relay; see the
[relay runbook](../operations/bmc-session-relay.md).

To use a session, the customer runs the connector, picks a profile their
offering allows, and points any Redfish tool at the local endpoint it prints:

```sh
datumctl metal bmc --profile Boot my-machine
```

## Tests

```sh
go test -race ./internal/staging -run 'Session|SiteGateways'
go test -race ./internal/bmcsession/sessionclient ./cmd/datumctl-metal-bmc
go test ./internal/api/... -run 'Session|Offering|IAM'
task standalone:test
```

The standalone smoke's `session` phase is the end-to-end check. It runs the
same session controller fleet-manager runs, on watches, with the real
connector binary, relay and site worker against the simulator's BMC.

The staging and session client tests need `KUBEBUILDER_ASSETS`; see
[Build, test and run](README.md#build-test-and-run).
