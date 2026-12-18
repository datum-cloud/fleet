---
status: provisional
stage: alpha
---

# Secure customer BMC access

[Documentation overview](../../README.md) · [Functionality guide](../../functionality/README.md)

- [Summary](#summary)
- [Motivation](#motivation)
- [Proposal](#proposal)
  - [User stories](#user-stories)
  - [What a customer can do](#what-a-customer-can-do)
  - [Guarantees](#guarantees)
- [Design details](#design-details)
  - [Relationship to other proposals](#relationship-to-other-proposals)
  - [Architecture](#architecture)
  - [API design](#api-design)
  - [Admission](#admission)
  - [Site execution](#site-execution)
  - [Redfish profile](#redfish-profile)
  - [Data path](#data-path)
  - [Ending a session](#ending-a-session)
  - [Results and failures](#results-and-failures)
  - [Customer installs](#customer-installs)
  - [Security](#security)
  - [Implementation decisions](#implementation-decisions)
  - [Acceptance tests](#acceptance-tests)
- [Production readiness review questionnaire](#production-readiness-review-questionnaire)
- [Implementation history](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure needed](#infrastructure-needed)

## Summary

A customer who holds a bare-metal Machine can open a short-lived management
session for it. Through the session, the customer's own tools speak standard
Redfish to that one server: they read its state, turn it on and off, and set a
one-time boot to the network or the local disk.

The customer never receives the BMC's address, its credentials, or access to
the management network. A session reaches only the server the customer holds,
and ends when the customer closes it, when it expires, or when the Machine is
deleted.

Fleet implements sessions behind a manager flag that is off by default. See
[BMC management sessions](../../development/bmc-management-sessions.md) for what
is built and what has run. Where this design and that page differ, that page is
current.

## Motivation

Some customers already run their own bare-metal provisioning systems, and those
systems drive servers through Redfish. Today a customer can set a Machine's
power through the Metal API, but cannot use an existing Redfish tool against it.

Giving customers the BMC directly is unsafe. A BMC exposes accounts, firmware,
network settings, and vendor extensions that can outlive an allocation and
affect the next customer. Its management network reaches every other server at
the site.

### Goals

- A customer's Redfish tools can observe, power, and one-time boot the server
  behind one Machine, and nothing else.
- Access uses the customer's normal Datum identity and permissions. No accounts
  are created on BMCs.
- A session cannot act on a server after the customer's hold on it ends.
- Session actions and every other action on the server run one at a time, in
  one order.
- The same customer contract works for every BMC vendor that Fleet qualifies.

### Non-goals

- General BMC administration: accounts, firmware, BMC network settings, logs,
  vendor extensions, or the BMC web interface, SSH, and IPMI.
- Customer virtual media. A BMC mounting media from a customer address would
  give customers a route from the management network.
- Serial or graphical console. Console access is a separate capability.
- Staff access. Staff act on servers through Device operations.
- Customer DHCP or PXE on Fleet's boot network.

## Proposal

### User stories

- A customer points an existing provisioning system at a session. The system
  sets a one-time network boot, power-cycles the server, and installs the
  customer's OS from the customer's own network.
- A customer runs a Redfish command-line tool through the Datum CLI to check
  why a server is off, then turns it on.
- A customer deletes a Machine while a session is open. The session ends before
  Fleet wipes the server for the next customer.

### What a customer can do

A provider decides, per offering, which session profiles its customers can
open:

| Profile | What the session allows |
| --- | --- |
| `Observe` | Read the server's identity, power state, and boot settings. |
| `Power` | `Observe`, plus power on, force off, restart, and power cycle. |
| `Boot` | `Power`, plus a one-time boot from the network or the local disk. |

The customer opens a session for a Machine, chooses a profile the offering
allows, and connects with the Datum CLI or a small connector that runs next to
their tools. The connector serves a local Redfish address, so ordinary Redfish
tools work against it without changes.

A Machine has at most one session at a time. A session lasts at most one hour,
and the customer must connect within one minute of it becoming ready.

### Guarantees

- A session reaches only the server allocated to its Machine. A Machine with
  the same name created later cannot use an earlier session.
- A session never shows the BMC's address, credentials, or the provider's
  records.
- While a session is open, Fleet runs no other action on that server. A power
  change requested on the Machine waits until the session ends.
- Deleting a Machine stops its session before Fleet cleans the server. The site
  refuses the session's commands once the stop reaches it.
- When Fleet cannot prove what a power or boot command did, the session result
  says so. After any session, the Machine shows its power as unknown until
  Fleet reads the server again.

## Design details

### Relationship to other proposals

- **[Device custody and operations](../device-operations/README.md):** a session
  is one more Device operation kind. It is admitted through the server's
  custody, holds custody for its whole lifetime, and runs under the custody
  fence like an installation or a power operation. This replaces the earlier
  draft's separate session binding, per-allocation epoch, and session journal.
  It changes custody and the site contract in one place: a kind can be marked
  stoppable, and the coordinator can stop a running operation of that kind.
  See [Stopping a session](#stopping-a-session).
- **[Machine allocation and installation](../machine-lifecycle/README.md) and
  [PXE installation](../pxe-installation/README.md):** both describe a
  provisioning session that attaches to an admitted Installation with a
  `CustomerRedfish` execution driver. This proposal drops that coupling. A
  session does not belong to an Installation, and there is no customer
  execution driver. See [Customer installs](#customer-installs). Both
  documents change to match once this proposal is accepted.
- **[Boot delivery methods](../boot-delivery/README.md):** Fleet's own boot
  network and virtual media serve only Fleet operations, and a session cannot
  mount media. Its references to provisioning sessions and the customer Redfish
  gateway change to match this proposal.
- **Fault tracking:** the custody proposal defines unknown outcomes and
  recovery holds, but [Fleet currently removes
  them](../../development/device-custody.md#failed-operations): an operation
  whose outcome Fleet cannot prove ends `Failed` and frees custody. Sessions
  follow the same rule. If Fleet later tracks unknown outcomes, sessions gain
  the same recovery holds as power.
- **[Datum Compute instance shell sessions][compute-shell]:** the transport
  follows Compute's pattern. The platform admits a short-lived session, then the
  client connects straight to the site through an encrypted relay, and the
  central API stays out of the data path.

### Architecture

```text
   customer tool ── Redfish ──> connector (customer side)
                                    │ encrypted stream
                                    v
   Metal API ──> Metal provider ──> session relay ──> site gateway ──> BMC
   (session)     (Device operation)                    (in the site process)
                        │                                    ^
                        v                                    │
                  custody coordinator ── site handoff ───────┘
```

1. The customer creates a `MachineManagementSession` in its project.
2. The Metal provider checks permissions and the offering, then creates a
   `DeviceManagementSession` operation in the provider project.
3. The custody coordinator admits the operation by updating the server's
   custody, and delivers it to the site through the site handoff.
4. The site starts a gateway for the operation. The gateway reads only that
   server's BMC credential and checks the BMC's pinned TLS key and system
   identity before it accepts a connection.
5. The connector reaches the gateway through the session relay. Redfish traffic
   travels only between the connector and the site.
6. When the session ends, the site returns a result with the operation's fence.
   The coordinator records it in custody, and the Metal provider shows it on the
   customer's session.

Central load grows with the number of sessions, not with Redfish traffic.

### API design

Names are provisional. Examples use synthetic data.

#### MachineManagementSession

The customer resource lives in the consumer project, in the Machine's
namespace. The spec is immutable. A different Machine, profile, key, or
lifetime needs a new session.

```yaml
apiVersion: metal.datumapis.com/v1alpha1
kind: MachineManagementSession
metadata:
  generateName: db-01-
  namespace: default
spec:
  machineRef: {name: db-01}
  profile: Boot                 # Observe | Power | Boot
  clientPublicKey: "ed25519:Hq3k...Zp0="
  ttl: 15m                      # at most 1h
status:
  phase: Ready                  # Pending | Ready | Ending | Ended
  connectBefore: "2026-12-09T19:01:00Z"
  expiresAt: "2026-12-09T19:15:00Z"
  connection:
    relayURLs: [https://relay.region-a.example.invalid]
    endpointID: "4b1e...9c07"
  result:                       # set once the session ends
    outcome: Succeeded          # Succeeded | Failed
    reason: ClosedByClient
    steps:
      - {action: PowerCycle, sentAt: "2026-12-09T19:03:12Z", proven: true}
  conditions:
    - {type: Ready, status: "True", reason: Delivered}
```

The connection fields are a meeting point, not a credential. Only the holder of
the private key that matches `clientPublicKey` can connect. Status never names
the provider project, the Device, or the BMC.

#### Offering access

The provider's `MachineOffering` already lists management access, such as
console modes and power control. It gains the session profiles its customers
can open:

```yaml
spec:
  access:
    powerControl: true
    managementSessionProfiles: [Observe, Power, Boot]
```

`Power` and `Boot` require `powerControl: true`. The consumer's `MachineClass`
shows the same list.

#### DeviceManagementSession

The Device operation lives in the provider project, next to its Device. It uses
the shared operation envelope.

| Field | Value |
| --- | --- |
| Creator | The Fleet provider for Metal |
| Authority | `allocationRef` |
| Required holder | `Allocation` |
| Inputs | Profile, client public key, lifetime |
| Name | The allocation's name and a counter |
| Stoppable | Yes |

Like every operation, it carries no consumer project name. Staff find the
customer through the MachineAllocation. Its name carries no text the customer
chose.

The coordinator sets the deadline at admission: admission time plus the
session's lifetime. The customer's `expiresAt` shows that deadline. Like every
operation, a session that the site never answers ends `Failed` once the
deadline and the coordinator's clock-skew margin have passed.

### Admission

The Metal provider creates the Device operation only if all of these hold:

1. The caller can create management sessions for the Machine. Read access to a
   Machine is not enough.
2. The Machine is allocated, and its allocation is not being released.
3. The offering, as accepted at allocation, allows the profile, and the
   provider has not suspended the customer's access.
4. The Machine has no other open session.

The coordinator then admits the operation like any other, by one conditional
update to custody. That update checks that custody is verified, that the holder
is this allocation, that no other operation is active, and that the Device's
identity still matches discovery.

A session waits in `Pending` while an installation or power operation runs.
If it is not admitted within five minutes, it ends with reason `Expired`, and
the customer opens a new one.

While a session holds custody, a power request from the Machine's `powerState`
waits in `Pending` and runs after the session. Session commands never change
`powerState`. The newest request wins: a `powerState` change the customer
makes during a session runs once the session ends, even if the session set a
different state.

Session admission sets no physical state. An admitted session that nobody
connects to ends at its connection deadline.

### Site execution

The site runs the session's gateway as the worker for this operation kind,
under the same contract as the install, wipe, and power workers:

- The gateway reads only its own Device's BMC credential. It checks the BMC's
  pinned TLS key and the system's identity before it accepts the connector.
  Unlike other workers, it checks them again before each power or boot command,
  because a session runs much longer than a single operation.
- The gateway records each power or boot command in the site journal before
  sending it. The journal refuses a command whose fence is below the site's
  stored fence.
- After a lost response, the gateway reads the server's state instead of
  sending the command again. It returns that uncertainty to the client as a
  Redfish error.
- Reads go to the BMC under the same per-Device request limits and credential
  back-off as discovery.
- The gateway stops at the operation's deadline.

Each site already reports its fence and its boot delivery methods to the
coordinator. It also reports its gateway's relay endpoint, which the Metal
provider copies to the customer's session once the coordinator delivers the
operation. The client then knows where to connect without the site writing to
the customer's project.

### Redfish profile

The gateway serves a virtual Redfish service with one system in it. Resource
IDs are local to the session and reveal no Device names.

| Request | Behavior |
| --- | --- |
| `GET /redfish/v1/` and `SessionService` | Service discovery and a login handled by the connector. Nothing is created on the BMC. |
| `GET /redfish/v1/Systems` and `/Systems/{id}` | The one system: identity, power state, and boot settings. |
| `POST /Systems/{id}/Actions/ComputerSystem.Reset` | `Power` and `Boot` profiles. `On`, `ForceOff`, `ForceRestart`, and `PowerCycle`, if the BMC offers them. Other reset types are refused, not substituted. |
| `PATCH /Systems/{id}` | `Boot` profile. Only a one-time boot override to `Pxe` or `Hdd`. Any other field is refused. |
| `GET /redfish/v1/TaskService` and its tasks | Progress of a power or boot command. |

Everything else is refused: accounts, managers, firmware updates, virtual
media, logs, vendor extensions, and any link outside this tree.

### Data path

The connector creates a key pair in memory and puts only the public key in the
session. It connects through the platform's session relay to the site gateway
and proves that it holds the private key, signing the session name, the time,
and the gateway's identity. The gateway accepts one connection per session.
A replayed signature or a second connector is refused.

The relay forwards an encrypted stream. It cannot read Redfish traffic and holds
no BMC credential. Sites connect outbound to the relay, so no inbound route
reaches the management network.

The connector serves Redfish on a local address with a certificate for that
session only. Closing the connector deletes the session.

### Ending a session

A session ends when its client disconnects, at its deadline, when the customer
deletes it, or when the Machine is deleted.

- **Disconnect or deadline:** the site closes the stream, waits for the command
  in progress to finish or reach its own time limit, and returns the result.
- **Customer delete before admission:** the Metal provider cancels the pending
  operation and removes the session.
- **Customer delete after admission:** the session keeps a finalizer and moves
  to `Ending`. The
  Metal provider stops publishing the connection details and asks the
  coordinator to [stop the operation](#stopping-a-session). Once the result is
  recorded on the session and in the activity log, the Metal provider removes
  the finalizer.
- **Machine deletion:** the allocation's holder moves to `Release`. The
  coordinator stops the session because its authority no longer matches the
  holder. The release wipe waits behind it like any other operation.
- **Lost site:** the operation ends `Failed` once its deadline and the
  clock-skew margin pass, as any other operation does. Until then, the release
  wipe waits.

#### Stopping a session

Custody today has no way to stop a running operation. A holder change does not
raise the fence, so an installation that is running when its Machine is deleted
runs to its result or deadline. A session cannot work that way: it would keep
power and boot access for up to an hour after the customer lost the server.

This proposal adds a stop for kinds marked stoppable. The coordinator stops a
running operation of such a kind when its requester asks, or when the holder no
longer matches the operation's authority:

1. In one custody update, the coordinator marks the active operation as
   stopping and raises its fence. The deadline does not change. Nothing new is
   admitted, so admission rule 4 is unchanged.
2. The coordinator delivers a stop assignment: the same operation at the new
   fence, marked as a stop.
3. The site raises its stored fence. The running gateway sees the higher fence,
   closes the stream, and stops. The journal refuses any further command from
   it. As with any worker stopped from outside, the gateway stores no result.
4. The site never starts a gateway for a stop assignment. It reads the
   session's journal, reads the server for any command that was journaled but
   not marked done, and stores the session's result at the new fence.
5. The coordinator accepts that result as it accepts any other, because the
   active operation now carries the new fence.

Until the stop reaches the site, the session keeps working, so the time to stop
equals the time to deliver through the site handoff. If the site never answers,
the operation ends `Failed` at its original deadline plus the clock-skew
margin.

This changes two contracts, and both documents change to match: custody in
[Device custody and operations](../device-operations/README.md), and the site
framework's [older-worker stop and results
rules](../../development/device-custody.md#what-the-framework-owns).

### Results and failures

The result lists each power or boot command the gateway sent, with the state the
gateway read before and after it. A session ends `Succeeded` when every command
it sent was proven, or it sent none. It ends `Failed` when the gateway could not
prove a command's effect, for example after a lost response that it could not
settle by reading the server.

After any session, including an `Observe` session, the Machine's power shows
`Unknown` until discovery reads the server again, because the session proves
no power state to custody. Fleet does not retry a session's commands.

### Customer installs

A customer that installs its own OS opens a `Boot` session, sets a one-time
network boot, and power-cycles the server. The server boots from a network
that the customer owns and that is attached to the server's data port through
the network services operator. Fleet's boot network never answers it. When the
install finishes, the customer's tool sets a one-time local-disk boot.

Fleet does not track that install. The earlier draft bound provisioning
sessions to an Installation with a customer execution driver, which needed
Fleet's boot network to chain to the customer's PXE service. That path does not
exist yet, and a customer network removes the need for it.

Once a session sends a boot override, the Machine's `currentInstallationRef`
stays set, so a later Fleet Installation still names it as its predecessor. The
Machine adds a condition, `InstalledOSCurrent` `False` with reason
`CustomerBootOverride`, which says that the server may no longer run that
Installation's OS. A succeeded Fleet Installation clears the condition.

### Security

| Threat | Control |
| --- | --- |
| Stolen customer credential | IAM limits who can open sessions. Sessions are short and audited. |
| Stolen session key | The key lives only in connector memory and works for one session and one connection. |
| Compromised relay | The stream is end-to-end encrypted, and the relay holds no BMC credential. |
| Session used after release | Custody admits a session only for the current holder. When the holder changes, the coordinator raises the session's fence, and the site refuses its commands once the higher fence arrives. The wipe waits for the session's result. |
| Target confusion | The gateway acts only on the Device in its operation, never on an address in a request, header, or Redfish link. |
| BMC replaced or swapped | The pinned TLS key and system identity are checked before connecting and before each command. |
| Persistent BMC changes | The profile excludes accounts, firmware, network settings, and vendor actions. |
| Compromised gateway | Each gateway can read only its own Device's credential. A compromise is a site incident that needs credential rotation. |

The customer's activity log records session creation, the caller, the profile,
start and end times, and the result. It records no keys, credentials, BMC
addresses, or Redfish bodies.

### Implementation decisions

Record these decisions before implementation:

- Whether the first connector ships inside the Datum CLI, as a separate
  connector, or both, and which Redfish tools it must support.
- Whether the session relay is Compute's relay or a separate deployment.
- Exact session limits: lifetime, connection window, commands per session, and
  request rate.
- How long a stop may take to reach a site before it counts as an incident.
- Which BMC models and firmware Fleet qualifies for the profile.

### Acceptance tests

- A standard Redfish client, through the connector, reads the system, sets a
  one-time network boot, and runs each offered power action.
- Accounts, managers, firmware, virtual media, vendor actions, and unlisted
  fields are refused.
- A customer without session permission, or with a profile the offering does
  not allow, cannot open a session.
- Two customers' sessions never reach each other's servers. A reused Machine
  name cannot use an earlier session.
- A power request on the Machine waits while a session is open, then runs.
- Deleting the Machine during a session raises the session's fence, the site
  refuses the session's next command, and the wipe is admitted only after the
  session's result.
- Deleting the session records its result before the session object is gone.
- A lost BMC response ends the session `Failed`, and the command is never sent
  twice.
- A replayed connection signature and a second connector are refused.
- No BMC address or credential appears in session status, logs, or errors.
- The central API carries no Redfish traffic.

## Production readiness review questionnaire

These answers describe the design. See the
[session relay guide](../../operations/bmc-session-relay.md) for the controls that
are built.

### How do operators enable or disable the feature?

Register the new resource and operation kind, deploy the site gateway and the
relay connection, and add session profiles to an offering. To disable sessions,
remove the profiles from offerings and stop admitting new sessions. Open
sessions end at their expiry.

### Does enabling the feature change any default behavior?

No. Offerings list no session profiles until a provider adds them.

### What must operators monitor?

Session admission refusals, time to ready, open sessions per site, failed
results, and gateway, relay, and BMC errors.

### What does the feature depend on?

Device custody, the site handoff, per-Device BMC credentials, BMC discovery,
IAM, and the session relay.

### Does the feature add API types or calls?

It adds `MachineManagementSession` and `DeviceManagementSession`, and one
offering field. Each session costs one custody admission, one delivery, and one
result.

## Implementation history

- 2026-11-11: First draft, with a separate session binding and Installation-bound
  provisioning sessions.
- 2026-11-13: A synthetic prototype passed CI. It was closed unmerged after the
  custody rework.
- 2026-12-09: Rewritten on Device custody, per-Device credentials, and the site
  handoff.
- 2026-12-14: Implemented behind a flag, in #658, #660, #662, #663 and #667.

## Drawbacks

- An open session blocks every other action on the server, including the
  customer's own power requests through the Metal API.
- Session start and stop both wait for site delivery, which today can take
  minutes.
- Custody gains a stop rule that only sessions use for now.
- A customer-installed OS is outside Fleet's installation records.
- The connector is one more thing the customer runs.

## Alternatives

- **A central Redfish proxy:** every request would cross a global service, which
  would need a route into every management network.
- **Customer VPN to the management network:** exposes every BMC at the site.
- **One Device operation per Redfish command:** each command would wait for
  site delivery, which can take minutes, and most Redfish tools would time out.
- **Sessions without custody:** a session and a Fleet operation could act on one
  BMC at once.
- **Binding sessions to an Installation:** needs Fleet's boot network to chain
  to customer PXE, which no site offers yet.

## Infrastructure needed

Tests need a provider project, two consumer projects, one site, a relay, and BMC
emulators that drop responses and rotate TLS keys. Qualification needs real BMCs
and a customer network attached to a server's data port.

[compute-shell]: https://github.com/datum-cloud/compute/blob/main/docs/enhancements/instance-shell-sessions/README.md
