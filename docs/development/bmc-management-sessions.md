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

**Status:** the API, admission, status mirroring, the end of a session and the
connector's use of the API are implemented and tested against a real API
server. fleet-manager serves them behind `--management-sessions`. They are
not usable end to end yet: nothing in fleet-manager reads the gateway's
connection details, so an admitted session stays `Pending` with
`AwaitingGateway` until its deadline. No site runs a session worker either.

## The customer API

`MachineManagementSession` is a namespaced kind in `metal.datumapis.com`.

| Field | Meaning |
| --- | --- |
| `spec.machineRef.name` | The Machine in the same namespace. |
| `spec.profile` | `Observe`, `Power` or `Boot`. |
| `spec.clientPublicKey` | The connector's Ed25519 key, `ed25519:` and the standard base64 of its 32 bytes. |
| `spec.ttl` | How long the session may serve once admitted. Default 15 minutes, at least one minute, at most one hour. |
| `status.phase` | `Pending`, `Ready`, `Ending` or `Ended`. |
| `status.connectBefore` | When the gateway stops waiting for the connector. |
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
   reach the gateway.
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

## Permissions

| Role | Grants |
| --- | --- |
| `metal.datumapis.com-viewer` | `list`, `get` and `watch` on sessions. |
| `metal.datumapis.com-session-operator` | The viewer, and `create` and `delete` on sessions. Opening a session needs this role. |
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

`--management-sessions` requires `--physical-customer-lifecycle`.

## Tests

```sh
go test -race ./internal/staging -run Session
go test -race ./internal/bmcsession/sessionclient ./cmd/datumctl-metal-bmc
go test ./internal/api/... -run 'Session|Offering|IAM'
```

The staging and session client tests need `KUBEBUILDER_ASSETS`; see
[Build, test and run](README.md#build-test-and-run).
