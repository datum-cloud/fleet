---
status: provisional
stage: alpha
---

# Device custody and operations

[Documentation overview](../../README.md) · [Functionality guide](../../functionality/README.md)

- [Summary](#summary)
- [Motivation](#motivation)
- [Proposal](#proposal)
- [Design details](#design-details)
  - [API design](#api-design)
  - [Admission](#admission)
  - [Site execution](#site-execution)
  - [Operations that do not prove their result](#operations-that-do-not-prove-their-result)
  - [Write order and crash recovery](#write-order-and-crash-recovery)
  - [Missing custody](#missing-custody)
  - [Customer data](#customer-data)
  - [Capacity status](#capacity-status)
  - [Decisions](#decisions)
  - [Acceptance tests](#acceptance-tests)
- [Production readiness review questionnaire](#production-readiness-review-questionnaire)
- [Implementation history](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure needed](#infrastructure-needed)

## Summary

Fleet records custody for each server in one `DeviceCustody` object. Custody
names who holds the server, the one operation running on it, and a fence.
Fleet admits every physical action on the server by updating that object.

Customers keep using the Metal API. Fleet fulfills Metal requests with typed
Device operations. Staff use the same operations for servers that no customer
holds.

Status: custody, installation, wipe, power, commissioning and the cleaning
policy are implemented. [Device custody and
operations](../../development/device-custody.md) describes the implemented
contract.

## Motivation

Customer installs, customer power changes, cleaning between customers,
commissioning, and staff power changes all act on the same BMC, disks, and boot
path. Without one record, each action needs its own lock, or has none, so two
actions can reach one BMC at once. A lock per allocation cannot cover staff
work, because staff work has no allocation.

### Goals

- One record per server says who holds it and what runs on it.
- Every physical action on a server goes through that record.
- Customer and staff work share one operation contract and one executor.
- Staff cannot act on a server that a customer holds.
- A server whose last operation Fleet cannot prove is not offered again until
  a new operation succeeds.
- Staff cannot read customer secrets.
- No new database.

### Non-goals

- Image catalog and bootstrap APIs. Metal owns them.
- Network attachment and address management.
- Cleaning policy content and assurance levels.
- Customer console access.
- How other Metal providers run their hardware.
- Recording an unknown outcome as a state of its own. An operation Fleet
  cannot prove ends `Failed`, and the requester creates a new one.

## Proposal

Three requesters create Device operations in the provider project:

- the Fleet provider for Metal, from Machines and Installations;
- the release controller, from deleted Machines; and
- staff.

The Fleet coordinator admits each operation by updating the server's custody,
then delivers it to the site that can reach the server.

![Every effect on a server passes through its custody record](diagrams/layers.svg)

### User stories

- A customer installs an operating system, then reinstalls it.
- A staff member commissions a new server so that it can be offered.
- A staff member power-cycles an unallocated server that stopped responding.
- A customer deletes a Machine, and Fleet wipes the server before reuse.
- An operator sees that an operation did not prove its result, and creates a
  new one.

### Relationship to other proposals

This enhancement changes these parts of the [machine
lifecycle](../machine-lifecycle/README.md):

- **[Provider execution and
  recovery](../machine-lifecycle/README.md#provider-execution-and-recovery):**
  per-Device custody and fencing replace per-allocation serialization and
  fencing. Operations add a `Pending` phase before `Admitted`.
- **[MachineAllocation
  record](../machine-lifecycle/README.md#machineallocation-record):** each
  allocation is named from its Machine's identity instead of a generated name.

The machine lifecycle's admission ordering, release gates, and status contract
are unchanged.

Staff power is one operation kind of this enhancement. Fleet keeps its
records as Kubernetes objects with a fixed write order instead of a
relational ledger.

## Design details

### API design

All kinds are in `fleet.datumapis.com` and live in the provider project, in the
namespace of their Device. The Fleet coordinator is the only writer of custody
and of operation status. Examples use synthetic data.

#### DeviceCustody

Each Device has one `DeviceCustody` with the same name.

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: DeviceCustody
metadata:
  name: server-example-001
  namespace: default
  finalizers: [fleet.datumapis.com/custody]
spec:
  deviceRef: {name: server-example-001}
  holder:
    type: Release              # None | Allocation | Release | Service | Retired
    allocationRef: {name: alloc-3b9d61c2}
    # Release only. Each entry is a machine lifecycle release gate.
    openGates: [Cleaning, Quota]
  fence: 43
  activeOperation:
    kind: DeviceWipe
    name: alloc-3b9d61c2-wipe-1
    fence: 43
    phase: Dispatched
    deadline: "2026-11-24T19:10:00Z"
  lastResult: {kind: DeviceInstallation, name: alloc-3b9d61c2-install-1, fence: 42, phase: Succeeded}
```

Custody keeps its fields in `spec` because it is a coordination record, like a
Kubernetes `Lease`, not desired state. The coordinator removes the finalizer
only after the holder is `Retired`. The Device is named by name only. Fleet
tells a Device recreated under the same name from the earlier one by a label
that records the Device's identity.

| Holder | Meaning |
| --- | --- |
| `None` | Nobody holds the server. |
| `Allocation` | A customer Machine holds the server. |
| `Release` | The allocation ended, and release gates are still open. |
| `Service` | A staff operation holds the server. |
| `Retired` | The server is out of service permanently. |

![Device custody holders and transitions](diagrams/custody-states.svg)

`Allocation` and `Release` name the same allocation. The release controller
reports evidence for each release gate, and the coordinator removes the gate
from `openGates`. The server leaves `Release` only when `openGates` is empty.

The coordinator sets holder `Retired` when inventory retires a Device whose
holder is `None`.

The fence rises when an operation is admitted and when an operation ends
without a result the coordinator accepted. A holder change does not raise it,
so an operation that is running when its Machine is deleted can still report
its result.

#### Operations

Every operation has a device, an authority, inputs, and a creator. The creator
must equal the authenticated caller. A Fleet validating webhook rejects any
other value and any change to it. Milo calls the webhook from its root API
server, because Milo does not apply admission policies stored in a project.
The spec of an operation never changes after it is created.

| Kind | Creator | Authority | Required holder | Inputs |
| --- | --- | --- | --- | --- |
| `DeviceInstallation` | Fleet provider for Metal, or staff | `allocationRef` or `serviceRequest` | `Allocation`, or `None` for staff | Image digest, bootstrap reference and digest, boot interface, target disks |
| `DevicePowerOperation` | Fleet provider for Metal | `allocationRef` | `Allocation` | Power action |
| `DevicePowerOperation` | Staff power operator | `serviceRequest` | `None` | Power action, reason, expected system UUID |
| `DeviceWipe` | Release controller | `allocationRef` | `Release` | Cleaning policy pinned at allocation, a plan for each drive |
| `DeviceCommissioning` | Staff commissioning operator | `serviceRequest` | `None` | Commissioning plan and digest |

No other creator and authority pairs are valid. Staff roles can read custody
and operations. They cannot read MachineAllocations unless a role grants it,
so they do not see which customer holds a server.

For example, an installation:

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: DeviceInstallation
metadata:
  name: alloc-3b9d61c2-install-1
  namespace: default
spec:
  creator: {username: system:serviceaccount:fleet-system:metal-provider}   # must be the caller
  deviceRef: {name: server-example-001}
  authority:
    allocationRef: {name: alloc-3b9d61c2}
  image: {name: debian-12, digest: "sha256:9f4ad8d8b8a6..."}
  bootstrap: {ref: sealed-5e0a7d, digest: "sha256:0c2b77e1d9a4..."}
  bootInterface: primary
  targetDisks: [disk-0]
```

Provider and release operations get names from the allocation and the request:
the Installation for installs, the Machine generation for power, and the step
number for wipes. Staff operations get generated names, because each one is a
new request.

The operation phases are those of the [machine lifecycle
operation](../machine-lifecycle/README.md#provider-execution-and-recovery),
plus `Pending`:

| Phase | Meaning |
| --- | --- |
| `Pending` | Not yet admitted. |
| `Admitted` | Custody names the operation. Nothing has been sent. |
| `Dispatched` | The site accepted the operation. |
| `Verifying` | The site is checking the success test. |
| `Succeeded` | The success test passed. |
| `Failed` | Admission refused it, the deadline passed, the evidence did not prove the result, or the site reported a failure. |
| `Cancelled` | Ended before admission: replaced, expired, or no longer matching the holder. |

A phase only moves forward, and an ended phase is final. Custody holds the
phase, result, and result evidence of the active operation, and operation
status copies them. The coordinator admits the next operation only after it
copies the previous result to the previous operation's status. If that
operation no longer exists, the coordinator skips the copy.

### Admission

![One Device operation from request to outcome](diagrams/operation-sequence.svg)

The coordinator admits an operation with one conditional update to custody,
only if all of these hold:

1. The creator, authority, and holder match a row of the operations table.
2. An `allocationRef` names the holder's allocation.
3. No operation is active.
4. The Device's identity matches current discovery.
5. No other Device that is not retired records the same BMC key digest.
6. Every check that the operation's kind defines for its own inputs passes.

A kind can add checks of its own inputs, such as the expected system UUID, and
its own refusal reasons. Every kind uses these shared reasons:

| Reason | Refused by |
| --- | --- |
| `CreatorNotPermitted` | Rule 1 |
| `HolderMismatch` | Rule 1 or 2 |
| `OperationInProgress` | Rule 3 |
| `DeviceIdentityMismatch` | Rule 4, including discovery that is not current |
| `SharedPublicKey` | Rule 5 |

The update sets the active operation, raises the fence, and sets a deadline. A
staff operation admitted from holder `None` also sets the holder to `Service`.
If another writer changed custody first, the update fails, and the coordinator
evaluates again.

Provider and release operations wait in `Pending` while another operation
runs, and are admitted oldest first. A newer power operation for the same
allocation cancels an older pending one. When the holder changes, the
coordinator cancels every pending operation that no longer matches it.

Staff operations never wait behind another operation. Admission refuses a staff
operation that cannot run now, because a queued request could run after its
reason is gone. A staff operation not admitted within five minutes, for
example because the coordinator is down, ends as `Cancelled` with reason
`Expired`.

Metal admission, including IAM, entitlement, and quota, still follows the
[machine lifecycle admission
ordering](../machine-lifecycle/README.md#admission-ordering). Custody orders
only physical work.

### Site execution

The federation layer delivers each admitted operation, its device snapshot,
and its sealed inputs to the site. The snapshot holds the BMC endpoint, system
UUID, boot MAC address, and BMC key digest that the coordinator captured at
admission. Sites hold no credentials that can change custody, operations, or
allocations. BMC discovery runs in the site and can write only the status of
the Devices that site serves.

Each site stores the highest fence it has seen for each Device. When an
operation arrives with a higher fence, the site raises its stored fence and
stops every older worker for that Device before it starts the new one.

The site runs one worker per operation. The worker:

1. reads that Device's BMC credential from the site;
2. checks the BMC's TLS key and the system identity, and fails without sending
   anything on a mismatch;
3. records each step in the site journal before sending it, and the journal
   refuses a step whose fence is below the stored fence;
4. after a crash or lost response, queries the server instead of sending again;
   and
5. stops at its deadline.

The site returns results with the operation's fence. The coordinator accepts a
result only if its fence matches the active operation's fence.

Each kind defines the evidence its result carries, such as the power state
before and after a reset. The coordinator records the evidence in custody with
the result. The site deletes its copy after the coordinator accepts or rejects
the result.

### Operations that do not prove their result

An operation ends `Failed` when its deadline passes without a proven result,
when its evidence is missing or does not prove the kind's success test, or when
the site cannot say what the server did. Fleet does not keep a separate state
for these. Ending the operation:

- clears the active operation and records the result;
- returns a `Service` holder to `None`, and leaves an `Allocation` or
  `Release` holder in place, so a failed installation does not drop the
  allocation and a failed wipe leaves the `Cleaning` gate open; and
- raises the fence when the result was not accepted, so the site stops the
  old worker and refuses its late result.

Nothing retries an operation. The requester creates a new one, and admission
treats it like any other. A failed installation leaves the Machine naming its
previous installation, even when the failure leaves the disk in an unknown
state. Withholding that predecessor after uncertain work is a known gap. A
server whose last commissioning failed stays out of the offered pool until a
newer commissioning passes.

### Write order and crash recovery

A conditional update on one object is atomic. Where one change spans two
objects, Fleet writes them in a fixed order and recovers from any crash between
them:

| Change | Order | After a crash between the writes |
| --- | --- | --- |
| Reserve quota and allocate | Quota claim, then MachineAllocation, both named from the Machine | The coordinator finds both by name. A claim for a deleted Machine is released. |
| Allocate a server | MachineAllocation, then custody | Creating the allocation fails if the name exists, so each Machine gets one allocation. An allocation without custody claims custody again. If another holder took the server, the coordinator deletes the allocation and selects again. No effect ran. |
| Admit or finish an operation | Custody, then operation status | Operation status is copied from custody again. |
| Deliver an operation | Custody, then site delivery | The coordinator delivers again from custody. The site ignores a fence it has already seen. |
| End a release | Custody to `None`, then MachineAllocation to `Released` | The coordinator marks the allocation `Released`. |

### Missing custody

Creating or importing a Device creates its custody with holder `None` and
fence zero, which sends nothing to the server. If custody goes missing for an
existing Device, the coordinator creates it again. Admission raises the fence
above every fence a serving site reports, so starting at zero reuses no fence.

Fleet does not rebuild custody from allocations or operations. If an
allocation that has not been released still names the Device, the new custody
is held for that allocation, so the server is not offered again until its
release wiped it. Deleting the custody of a Device nothing else names frees
it.

### Customer data

Operations carry no customer secrets and no consumer project names. The Fleet
provider copies each bootstrap payload into a sealed store in the provider
project. Only the coordinator and the federation layer can read that store.
The operation carries an opaque reference and a digest.

Federation delivers the payload to the site with the operation. Only that
operation's worker can read it, and the site deletes it when the operation
ends. Fleet treats a bootstrap payload as secret as a whole, because customers
put passwords and tokens in user data.

Staff identify the customer through the MachineAllocation, which names the
consumer project and Machine.

### Capacity status

The capacity projector derives MachineCapacity conditions:

- `Prepared` needs a succeeded commissioning under the current plan.
- `Healthy` needs current evidence from commissioning and discovery.
- `Available` also needs holder `None` and an enabled allocation policy.

### Decisions

- A commissioning plan is qualified by being stored and current. No second
  person approves it.
- A second person does not confirm any operation, because recovery decisions
  no longer exist.
- Staff roles read custody and operations. They read MachineAllocations only
  when a role grants it.
- Each site keeps its fences and journal in memory. A restarted site forgets
  both, and the coordinator's fence, which never falls, covers the gap.

### Acceptance tests

These scenarios are covered by tests against a real API server and by the
multi-plane runs:

- Two allocators race for one server, and one wins.
- An allocator retries after a lost response and does not claim a second
  server for the same Machine.
- A staff operation names a customer allocation, and admission refuses it.
- A staff operation targets an allocated or releasing server, and admission
  refuses it without sending anything.
- A worker passes its deadline, the operation ends `Failed`, and the site
  stops the worker.
- A delayed worker tries a step after a newer operation is admitted, and the
  site journal refuses it.
- Custody is deleted and restored, and the server is not freed while an
  allocation still names it.
- A Machine is deleted during installation. Release waits for the installation
  to end, then wipes the server.
- No staff role can read a bootstrap payload.

## Production readiness review questionnaire

### How do operators enable or disable the feature?

Register the kinds, webhook, and IAM resources, then deploy the coordinator and
site executors. To disable it, pause admission of new requests. Running
operations continue.

### Does enabling the feature change any default behavior?

No. Creating custody for an existing Device sends nothing to the server.

### What must operators monitor?

Operations that end `Failed`, long-running releases, rejected fences, and
sites that stop reporting.

### What does the feature depend on?

Milo for project APIs, IAM, and quota. Federation to reach sites. Inventory and
BMC discovery for Device facts.

### Does the feature add API types or calls?

It adds `DeviceCustody`, the operation kinds, and one admission webhook. Each
operation phase change is one custody write and one status copy.

## Implementation history

- 2026-11-24: Proposed.
- Custody, installation, wipe, and the release gates were implemented, and
  every deployment mode moved onto them. Sites run the Redfish, local VM and
  simulated workers behind one contract.
- Staff and customer power operations and the cleaning policy were
  implemented.
- Commissioning, with plans and burn-in, was implemented. Capacity status
  derives from its evidence.
- Recovery holds, unknown outcomes, the recovery operation and custody
  rebuilding were dropped. An operation that cannot be proven ends `Failed`.

## Drawbacks

- Every action depends on the coordinator and the custody object.
- Several operation kinds add resources to register and grant.
- A site that restarts forgets its journal, so an operation it began and
  cannot observe ends `Failed` and a person decides what to do with the server.
- The allocator claims one server at a time, so it cannot claim several servers
  atomically.

## Alternatives

- **One operation kind with a `type` field:** IAM grants permissions per kind,
  not per field. A staff role that can request power could also request an
  installation.
- **Desired state per Device:** Wipes and resets are one-time actions.
  Reapplying desired state can repeat them, and the site needs the exact
  admitted operation.
- **Private records for customer work:** Customer and staff work would keep two
  admission paths and two locks.
- **A relational ledger:** It adds a database. Fixed write order and
  deterministic names give the same guarantees without one.
- **A lock per allocation:** Staff work has no allocation.
- **A recovery hold with a recovery operation:** It keeps the server out of
  use until a person settles it, at the cost of a state and an operation
  kind. Ending the operation `Failed` and requiring a new one is simpler.

## Infrastructure needed

Testing needs one provider project, two consumer projects, one site, and BMC
emulators that can drop responses, stall, and rotate TLS keys. Hardware
qualification needs reachable BMCs and a boot network.
