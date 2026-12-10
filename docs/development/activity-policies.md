# Activity policies

[Implementation status](README.md) · [Configuration](../../config/README.md)

Fleet ships one Milo ActivityPolicy for each of 26 kinds, so every change to a
server, an inventory record, an offering or a customer's machine reads as one
sentence with who made it and, when the writer gave one, why. They are slice 10
of the asset-clarity proposal. The History tab (slice P5) and `datumctl
activity` read the sentences they produce.

Status: **implemented and tested offline**. activitytool v0.11.0 validates
every policy and runs 2,142 sentence tests that cover every rule. Staging
Milo answers ActivityQuery with Fleet's sentences in full (read 2026-12-10:
install runs, wipes, power operations, allocations and sale changes of a
staging server, with their actions and actors), so it applies the policies
and records bodies for these kinds. Elsewhere, until Milo records request and
response bodies for Fleet's API groups, only the shorter sentences below
appear. See
[What has to happen before they run](#what-has-to-happen-before-they-run).

## What a change reads like

| Change | Sentence |
| --- | --- |
| Staff power-cycle a server | `alice@example.com asked to power-cycle server srv2-rk01-dfw3: Clear a stuck PCIe device` |
| The power cycle finishes | `Power cycle of server srv2-rk01-dfw3 succeeded` |
| The BMC refuses it | `Power cycle of server srv2-rk01-dfw3 failed: the BMC presented a key that is not approved` |
| Staff reconnect a cable | `alice@example.com reconnected cable srv2 eth0 between srv2-rk01-dfw3 eth0 and sw1-rk01-dfw3 Ethernet12: Moved to a spare switch port after port 11 failed` |
| Staff put a server up for sale | `alice@example.com put server srv2-rk01-dfw3 up for sale in pool dfw3-general: Qualified after the PSU swap` |
| Staff take it off sale | `alice@example.com took server srv2-rk01-dfw3 off sale` |
| netbox-provider imports a record | `netbox-provider imported cable srv2 eth0 from NetBox (dcim.cables #380, mapping staging-full-10)` |
| netbox-provider changes a record | `netbox-provider updated cable nb-cable-380 from NetBox (dcim.cables #380, mapping staging-full-10)` |
| netbox-provider gives up a record another writer created | `netbox-provider released its fields on device srv2.rk01.dfw3` |
| Fleet allocates a server | `Fleet allocated server srv2-rk01-dfw3 to machine web-1 in project acme-prod` |
| Staff retire a Device | `alice@example.com retired device srv2.rk01.dfw3: <reason>` |
| Staff grant a project an offering | `alice@example.com gave project acme-prod access to offering general-purpose` |
| A customer turns a machine off | `carol@example.com turned machine web-1 off` |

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
`system:netbox-provider@netbox.miloapis.com`, which Milo takes as the username
(infra `apps/netbox-provider-system/staging/fleet-certificate.yaml`); only that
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
body, never from the stored object, so a later write never inherits an old
reason. A write without one reads without
the `: <reason>` suffix. This is a **proposed contract**: today no Fleet writer
sends the annotation. Put up for sale (slice 7) and bulk actions (slice P3)
should send it, and P3 should put its request ID in it.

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
- A create with `generateName` when Milo records no bodies, because the request
  names nothing.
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
label. ActivityQuery adds linked UIDs to `spec.relatedUIDs`. A registered
server's sale settings are named `device-<Device UID>`. So one filter finds a
server's changes, operations, allocations and sale changes:

```text
'<device uid>' in spec.relatedUIDs
  || (spec.resource.kind == 'Device' && spec.resource.name == '<device name>')
  || (spec.resource.kind == 'MachineCapacity' && spec.resource.name == 'device-<device uid>')
```

A Cable names Devices only by name, so its sentences carry no Device UID. A
server's cable changes are found by listing the Cables that name the Device
and filtering on their names; the History tab (slice P5) does not do this
yet, so it lists no cable changes.

## What has to happen before they run

Staging is past steps 1 and 2: an ActivityQuery in the `datum-cloud` project
on 2026-12-10 (`spec.filter` as in the section above, for a staging server)
returned full sentences with actions, actors and allocations. Fleet's
controllers came back as actor type `system` with changeSource `system`, and
staff as type `user` with changeSource `human`. Production is not past steps
1 and 2, and step 3 is open everywhere.

1. **Milo must record Fleet's request and response bodies.** Production Milo's
   audit policy logs `fleet.datumapis.com`, `metal.datumapis.com` and
   `provider.metal.datumapis.com` at the `Metadata` level. Without bodies the
   policies still name the actor and the record, but not the action, the
   server, the reason or the NetBox source: a power cycle reads `alice@example.com
   requested a power operation`, a cable change `alice@example.com changed
   cable c-srv2-eth0`. The tests cover both levels. infra must add these
   groups to the `RequestResponse` rule for `create`, `update`, `patch` and
   `delete`, leaving `sealedpayloads` at `Metadata` because it holds sealed
   bootstrap data.
2. **infra must apply the policies.** `config/milo/activity/policies` is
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
