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

## The datumctl metal plugin

Customers use sessions through `datumctl metal`, a datumctl plugin built on
datumctl's plugin SDK. The binary is `datumctl-metal`.

| Command | Session profile | What it does |
| --- | --- | --- |
| `datumctl metal power status MACHINE` | `Observe` | Reads the power state, last reset time and boot override. |
| `datumctl metal power on\|off\|restart\|cycle MACHINE` | `Power`, or `--profile Boot` | Sends `On`, `ForceOff`, `ForceRestart` or `PowerCycle`. |
| `datumctl metal boot pxe\|disk MACHINE [--restart]` | `Boot` | Sets a one-time boot override, `Pxe` or `Hdd`. `--restart` then sends `ForceRestart`, or `On` when the server is off. |
| `datumctl metal bmc MACHINE` | `--profile`, default `Observe` | Serves the session's Redfish service on a loopback address for any Redfish tool, until Ctrl-C. |
| `datumctl metal access [request]` | None | Shows or requests Bare Metal for the project. |

The plugin also installs OS images, without a session. Its `images`,
`install`, `reinstall` and `installations` commands are described in
[installing an OS with the Bare Metal CLI](../enhancements/metal-cli-os-installation/README.md),
and [OS installs from the plugin](#os-installs-from-the-plugin) below says what
is implemented.

### Install and run

```sh
datumctl plugin install metal
datumctl metal power status worker-01
datumctl metal boot pxe --restart worker-01
datumctl metal power restart -o json worker-01
```

`datumctl plugin install` finds the plugin in the datumctl plugin catalog.
Each published Fleet release carries the plugin's archives and
`checksums.txt`. A direct GitHub install names the plugin after the
repository, so `datumctl plugin install datum-cloud/fleet` does not find
these archives; before the catalog lists the plugin, download an archive
from the release and put `datumctl-metal` on `PATH`.

`--project`, `--org` and `--output` come from the SDK and default to what
datumctl selected. `--namespace` is the Machine's namespace, default
`default`.

### Power and boot commands

Each `power` and `boot` command opens its own session, sends its commands to
the session's local Redfish endpoint, ends the session, and waits for the
result the session records, up to `--timeout` (default three minutes). It
reaches the BMC only through that endpoint, the same one `bmc` serves. A
boot override is the target and `Once`; the site adds
`BootSourceOverrideMode` where the BMC needs it.

The site reads the server after each command until it shows the command's
effect, for up to 90 seconds. The command reports each command from the
session's recorded result:

| Result | Meaning |
| --- | --- |
| `Proven` | The session recorded the command, and a read of the server showed its effect. |
| `Unproven` | The session recorded the command as sent, and no read showed its effect. A BMC that reports no `LastResetTime` cannot show a restart of a server that stays on; the reason says so. |
| `Unknown` | The command may have been sent, and the session's result does not say what happened, or could not be read. |
| `Refused` | The command was not sent: the offering does not allow the profile, the profile does not allow the command, or the BMC does not offer it. |

A command is never reported `Proven` unless the session recorded it so.
`boot --restart` does not restart a server whose override was not shown set.
It reads the power state once, before the override, to choose between
`ForceRestart` and `On`. A server that changes state meanwhile may get the
wrong one; the session then records it as refused or not proven.
Only one session may be open on a Machine, so these commands run one after
another.

`-o json` and `-o yaml` print the report: the server as read, each command's
result and reason, and the session's outcome.

### Bare Metal access check

Before any session command, the plugin checks the project's
`ServiceEntitlement` for Bare Metal (`metal.datumapis.com`) with the service
catalog's activation package, as the compute plugin does. A session command
acts on a Machine that already exists, so the check never requests access:

| Project's access | Result |
| --- | --- |
| Active | The command runs. |
| Not requested | Exits 10 and names `datumctl metal access request`. |
| Pending approval or processing | Exits 12. |
| Denied or revoked | Exits 11. |
| Bare Metal unavailable, or no service catalog in the project | Exits 13. |
| No published Bare Metal Service in the catalog | Exits 1, and names `datumctl services list`. |

`datumctl metal access` shows the state and `datumctl metal access request`
asks the provider, whose approval it needs. The `services` commands are
datumctl's own, so the plugin does not repeat them.

The Service ships as `Draft` (see `config/components/service-catalog`). The
access check finds only a published Service, so session commands work through
datumctl only where the deploying repository publishes it.

### With a kubeconfig

`--kubeconfig <path>`, optionally with `--context <name>`, uses a kubeconfig
that reaches the project control plane, instead of datumctl's project and
credentials. That API is not a Datum Cloud project, so the access check is
skipped. The standalone smoke runs `datumctl-metal bmc` this way. Without
datumctl and without `--kubeconfig`, the plugin stops rather than use
whatever kubeconfig the environment holds; `--context` alone is refused.

### Exit codes

| Code | Meaning |
| --- | --- |
| `0` | Done; every command proven. |
| `1` | An error, or a command refused. For install commands, also a check that refused before writing, or a failed Installation. |
| `2` | Invalid input. Nothing was sent. |
| `3` | A command was sent, or may have been, and not proven. Read the server before sending another. For install commands: the create's answer was lost, a wait ran out of time or lost its Installation, or the request was created other than as confirmed. |
| `9` | A declined or mistyped install confirmation, or a declined prompt of the access check. Nothing was sent. |
| `10` to `13` | The access check, as the service catalog documents them. |
| `130` | Install commands only: interrupted before the create was sent, or while waiting. Anything already created continues. |

The plugin waits up to seven minutes for `Ready`, then gives up. A session
that ends first reports its result.

### OS installs from the plugin

`images list|get`, `install`, `reinstall` and `installations list|get|describe|wait`
are implemented in `cmd/datumctl-metal` and tested against a fake project API
(`go test ./cmd/datumctl-metal`). One test runs `install` and `reinstall`
against an envtest API server with the packaged CRDs, and checks the stored
requests with the manager's SSH key check; it needs `KUBEBUILDER_ASSETS`, as
`task test:envtest` sets. They read and write Machines, Installations
and MachineImages directly; they open no session. They check Bare Metal access
like the session commands and take `--namespace`, `--kubeconfig` and
`--context`.

The tests cover the checks that refuse before writing, a rerun that finds the
first request, a lost create answer, a predecessor conflict, refusal without a
terminal and `--yes`, withdrawn and unpublished images, every `wait` exit
code, the split of `-o json` output from the plan on stderr, the disk-outcome
guidance, and SSH keys refused, dropped or accepted by the API. No live
project has run them yet.

Exit 130 before the create is sent is the process ending on Ctrl-C, which
the tests do not exercise. On Unix, where datumctl replaces itself with the
plugin, the shell sees 130. A `wait` follows the one Installation it started
with, so one deleted and created again under the same name exits 3.

With `--ssh-key`, the plugin sets `spec.bootstrapConfigRef.name` to
`ssh-authorized-keys` with the keys, as the CRD requires, and counts both as
part of the request when a rerun looks for it. Against an API without the SSH
key field, `--ssh-key` exits 1 at its dry run. No live project has run the
plugin's install yet.

`-o json` and `-o yaml` print objects without `metadata.managedFields`. A
`--ssh-key` file may hold at most 64 KiB. A file with a PEM private key
block, such as `-----BEGIN OPENSSH PRIVATE KEY-----`, is refused by name, and
any other entry that says `PRIVATE KEY`, even in its comment, is refused by
the service's own key check, as the CRD refuses it.

### Releases

Publishing a Fleet release runs the `release-plugin` workflow. It builds the
plugin for Linux, macOS and Windows with `.goreleaser-plugin.yaml`, attaches
the archives and `checksums.txt` to the release, and opens a pull request in
the datumctl plugin catalog that points `metal` at the new version. That
pull request updates an existing catalog entry, so the first entry is added
by hand. The workflow needs the release bot app's secrets.

## Running it

```sh
fleet-manager --physical-customer-lifecycle --management-sessions ...
```

`--management-sessions` requires `--physical-customer-lifecycle` or
`--synthetic-staging`. In both modes the session controller reads relay
endpoints from the same site routing the custody coordinator delivers through.
Each serving site must run its session worker, which needs the relay; see the
[relay runbook](../operations/bmc-session-relay.md).

## Tests

```sh
go test -race ./internal/staging -run 'Session|SiteGateways'
go test -race ./internal/bmcsession/sessionclient ./internal/bmcsession/machineaction ./cmd/datumctl-metal
go test ./internal/api/... -run 'Session|Offering|IAM'
task standalone:test
```

The standalone smoke's `session` phase is the end-to-end check. It runs the
same session controller fleet-manager runs, on watches, with the real
connector binary, relay and site worker against the simulator's BMC.

`./cmd/datumctl-metal` runs every command against a simulated session: a
real gateway and Redfish view over an in-memory relay, and a fake BMC that can
or cannot show a restart. The staging and session client tests need
`KUBEBUILDER_ASSETS`; see
[Build, test and run](README.md#build-test-and-run).
