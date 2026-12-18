# Activity policies

[Implementation status](README.md) · [Configuration](../../config/README.md)

Fleet ships one Milo ActivityPolicy for each of 31 kinds, so every change to a
server, an inventory record, an offering or a customer's machine reads as one
sentence with who made it and, when the writer gave one, why. They are slice 10
of the asset-clarity proposal. The History tab (slice P5) and `datumctl
activity` read the sentences they produce.

Status: **implemented and tested offline**. activitytool v0.11.0 validates
every policy and runs sentence tests that cover every rule. Where Milo
records request and response bodies for Fleet's API groups, ActivityQuery
answers with Fleet's sentences in full (install runs, wipes, power
operations, allocations and sale changes, with their actions and actors).
Elsewhere, until Milo records request and
response bodies for Fleet's API groups, only the shorter sentences below
appear. See
[What has to happen before they run](#what-has-to-happen-before-they-run).

## What a change reads like

| Change | Sentence |
| --- | --- |
| Staff power-cycle a server | `alice@example.com asked to power-cycle server node7-rack9-ex1: Clear a stuck PCIe device` |
| The power cycle finishes | `Power cycle of server node7-rack9-ex1 succeeded` |
| The BMC refuses it | `Power cycle of server node7-rack9-ex1 failed: the BMC presented a key that is not approved` |
| Staff reconnect a cable | `alice@example.com reconnected cable node7 eth0 between node7-rack9-ex1 eth0 and sw9-rack9-ex1 Ethernet12: Moved to a spare switch port after port 11 failed` |
| Staff put a server up for sale | `alice@example.com put server node7-rack9-ex1 up for sale in pool ex1-general: Qualified after the PSU swap` |
| Staff take it off sale | `alice@example.com took server node7-rack9-ex1 off sale` |
| netbox-provider imports a record | `netbox-provider imported cable node7 eth0 from NetBox (dcim.cables #380, mapping full-10)` |
| netbox-provider changes a record | `netbox-provider updated cable nb-cable-380 from NetBox (dcim.cables #380, mapping full-10)` |
| netbox-provider gives up a record another writer created | `netbox-provider released its fields on device node7.rack9.ex1` |
| Fleet allocates a server | `Fleet allocated server node7-rack9-ex1 to machine web-1 in project acme-prod` |
| Staff retire a Device | `alice@example.com retired device node7.rack9.ex1: <reason>` |
| Staff grant a project an offering | `alice@example.com gave project acme-prod access to offering general-purpose` |
| A customer turns a machine off | `carol@example.com turned machine web-1 off` |
| Staff add a note to a server | `alice@example.com added a note to device srv2-rk01-dfw3` |
| A note admin deletes it | `admin@example.com deleted note note-x7k2p from device srv2-rk01-dfw3` |

[`test/activity-policies/journeys.test.yaml`](../../test/activity-policies/journeys.test.yaml)
holds these cases with their full audit events.
[`coverage.test.yaml`](../../test/activity-policies/coverage.test.yaml) holds
one case for every rule, and the requests no rule may describe.

An inventory record is named by its `spec.displayName`, or by its object name
when the audit event carries no display name. Words follow
the proposal's vocabulary: a MachineCapacity is a server's *sale
settings*, a DeviceClaim a *planned slot*, a MachineOfferingAssignment an
*access grant*, a DeviceCommissioning a *qualification*. Sentences in a
customer's project (Machine, Installation) use customer words only.

### Who

Every sentence names the authenticated actor of the audit event, never text a
caller put in the request. People appear by their username, linked. Fleet's
controllers authenticate as `system:<name>@fleet.datumapis.com` and read as
**Fleet**. netbox-provider authenticates with a client certificate whose CN is
`system:netbox-provider@netbox.miloapis.com`, which Milo takes as the username; only that
username reads as **netbox-provider**. A person who sends
`fieldManager=netbox-provider` is still named as themselves. Any other identity
appears by its username. The Activity record keeps the full identity in
`spec.actor`.

### Why

An operation's reason is its `spec.authority.serviceRequest.reason`, which
staff must give, or the allocation it serves.

Any other write can carry a reason in the annotation
`fleet.datumapis.com/change-reason`, **in the same request** that makes the
change: a create, or a merge or apply patch that sets it. A JSON Patch request
carries no reason the policies read. The policies read it only from the request
body, never from the stored object. Clearing the annotations or the reason
with a null merge-patch value supplies no reason. A later write never inherits an old
reason. A write without one reads without
the `: <reason>` suffix. This is a **proposed contract**: today no Fleet writer
sends the annotation. Put up for sale (slice 7) and bulk actions (slice P3)
should send it, and P3 should put its request ID in it.

Registration admission accepts the annotation on registered capacity beside
any change it allows, so a sale write can carry it. The annotation stays on
the stored object, so a full update built from a read (`kubectl edit`, a PUT)
sends the last reason again in its request body, and the History sentence
repeats it. A writer sends a fresh reason with every write, or sets the
annotation to null in a merge patch when it has none.

### What is left out

- Requests that failed, were refused, or were dry runs: every rule matches only
  a 2xx response without `dryRun=` in the request URI.
- Status writes, except an operation's final phase. The custody coordinator
  writes an operation's status once per phase, so a power cycle reads as one
  request and one result. Capacity, allocation, Machine and Installation status
  is rewritten as controllers observe it and is not described; describing it
  needs controller events (proposal §5, Activity).
- Fleet controllers' own writes to the main resource of a record, such as
  finalizers, labels, custody rewrites, or a lifecycle or sale change. Only
  people's changes are described; Fleet's creates and deletes are described
  too.
- Reads and collection deletes, including those by netbox-provider. Import
  rules require a named create, patch or update. A 201 response includes
  server-side apply creation; only patches and updates can describe changes
  or releases. Named deletes use the ordinary delete rule.
- Unnamed updates, patches and deletes. A `generateName` create can use the
  response name. Without bodies only operation requests have an unnamed fallback.
- A note's text. A note's sentences, its deletion's included, link its record;
  the History tab reads the text from the note. Deleting a note, for example one that
  holds a secret, then removes its text, which activity would keep.
- netbox-provider's second write after each create, which records only its
  applied digest. It is recognised because the record's generation is still 1;
  an importer write that changes only labels on a record whose spec never
  changed is left out with it.
- `MachineAssignment` (fleet#313), which is not merged; add its policy with
  slice R1. `SealedPayload`, `MachineImage` and `MachineImagePublication`
  have no policy.

## How the History tab finds a server's changes

An Activity names its own resource, and an operation's or allocation's links
name the server with the Device's UID, from the `fleet.datumapis.com/device-uid`
label. ActivityQuery adds linked UIDs to `spec.relatedUIDs`. A server's sale
settings are named after its slot, the Device's `spec.claimRef`. So one
filter finds a server's changes, operations, allocations and sale changes:

```text
'<device uid>' in spec.relatedUIDs
  || (spec.resource.kind == 'Device' && spec.resource.name == '<device name>')
  || (spec.resource.kind == 'MachineCapacity' && spec.resource.name == '<device claim name>')
```

An [asset note](asset-notes.md) links the record it is about with that record's
UID, so the same filter finds a server's notes when the note names the Device.
A note on the sale settings carries the MachineCapacity's UID instead, so the
portal writes a server's notes on its Device.

A Cable names Devices only by name, so its sentences carry no Device UID. A
server's cable changes are found by listing the Cables that name the Device
and filtering on their names; the History tab (slice P5) does not do this
yet, so it lists no cable changes.

## What has to happen before they run

An environment is past steps 1 and 2 when an ActivityQuery (`spec.filter` as
in the section above, for one server) returns full sentences with actions,
actors and allocations. There, Fleet's controllers come back as actor type
`system` with changeSource `system`, and staff as type `user` with
changeSource `human`. Step 3 is open everywhere.

1. **Milo must record Fleet's request and response bodies.** A Milo audit
   policy may log `fleet.datumapis.com`, `metal.datumapis.com` and
   `provider.metal.datumapis.com` at the `Metadata` level. Without bodies the
   policies still name the actor and the record, but not the action, the
   server, the reason or the NetBox source: a power cycle reads `alice@example.com
   requested a power operation`, a cable change `alice@example.com changed
   cable c-node7-eth0`. The tests cover both levels. The deployment must add these
   groups to the `RequestResponse` rule for `create`, `update`, `patch` and
   `delete`, leaving `sealedpayloads` at `Metadata` because it holds sealed
   bootstrap data.
2. **The deployment must apply the policies.** `config/milo/activity/policies` is
   published in the Fleet bundle as `milo/activity/policies`. Apply it to Milo
   with its own Flux Kustomization that depends on the activity API
   (`milo-api-registration` and `activity-apiserver` in `activity-system`), the
   way `services-milo-activity-policies` applies the service catalog's.
   `config/milo` does not include it, so an activity outage cannot block
   Fleet's CRDs and webhooks.
3. **Confirm the owner labels.** The policies carry
   `meta.datumapis.com/service: fleet` and `meta.datumapis.com/team: sre`,
   which route a failing policy's alerts. The platform service catalog has no
   entry for bare-metal Fleet; its `fleet` is a former name of the Kubernetes
   service.

## Reading the policies

Rules are tried in order and the first match wins, so each policy lists its
most specific rules first: netbox-provider's writes, then a person's named
action (put up for sale, retire), then the plain create, delete and change.

For JSON Patch, a specific action requires a non-`test` operation targeting
the exact field or a child path. A test alone or a similarly named sibling
can still fall through to a generic change, not a specific action.

Every rule requires no `dryRun=` in the request URI, and a status code below
300 unless it reads the object, because the activity processor evaluates failed
and dry-run requests too and a matched rule always records an activity. A
refused request's response is a Status with no `spec`, so a rule that reads the
object cannot match one. Milo omits the `RequestReceived` audit stage, so every
write event carries both fields. Each tested request is also run as a dry run,
as a refused request and, for an update, against the status subresource, and
none may record an activity.

A rule that reads the object requires `has(audit.responseObject.spec)`, and a
later rule describes the same change from `audit.objectRef` alone, because
Milo records bodies only at the `RequestResponse` audit level. A field is
checked with `has()` only where it can be absent, because an audit rule that
errors sends the event to the dead-letter queue.

## Changing the policies

The policies share their guards and phrases. Edit
[`hack/activity-policies/policies.py`](../../hack/activity-policies/policies.py)
and
[`coverage_tests.py`](../../hack/activity-policies/coverage_tests.py), not the
YAML, then regenerate:

```sh
hack/activity-policies/policies.py config/milo/activity/policies
hack/activity-policies/coverage_tests.py > test/activity-policies/coverage.test.yaml
```

Check and test them:

```sh
hack/validate-activity-policies.sh   # the YAML matches the generators
task activity:test                    # also runs activitytool in its pinned image (needs Docker)
```

`hack/validate-activity-policies.sh` also runs the tests when `ACTIVITYTOOL`
names an activitytool binary. CI runs the generator check in the `ci`
workflow's harness job, and activitytool in the `activity-policies` workflow,
which requires every policy to have a test.
