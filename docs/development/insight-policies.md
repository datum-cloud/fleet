# Insight policies

[Implementation status](README.md) · [Configuration](../../config/README.md)

Fleet ships three Milo InsightPolicies that turn a server's status into a
worklist for staff: a BMC key nobody has approved, a server that is ready but
not for sale, discovery that fails or is out of date, a qualification that ran
past its deadline. Each finding becomes an `Insight` in the provider project.
Staff can acknowledge, snooze, assign or resolve it. These policies are
slice 14b of the asset-clarity proposal (§5, Capabilities).

Status: **implemented and tested offline**. `go test ./test/insight-policies/`
checks every policy against the Insights admission rules and runs 32 fixture
cases. Each rule fires on at least one fixture, and each policy has fixtures
on which no rule fires. No Milo applies the policies yet. See
[What has to happen before they run](#what-has-to-happen-before-they-run).

## The rules

| Policy | Kind | Rule | Severity | Fires when |
| --- | --- | --- | --- | --- |
| `fleet-devices` | `Device` | `bmc-key-unapproved` | warning | `Authenticated=False`, reason `PinNotApproved` |
| | | `bmc-key-changed` | critical | `Authenticated=False`, reason `PinMismatch` |
| | | `bmc-key-shared` | critical | `PublicKeyUnique=False` |
| | | `discovery-failing` | warning | `Discovered=False` for any reason except the two key reasons above |
| | | `bmc-unreachable` | warning | `Reachable=False`, reason `ConnectFailed` |
| | | `identity-mismatch` | warning | `IdentityMatched=False` |
| `fleet-server-sale` | `MachineCapacity` | `server-ready-not-for-sale` | info | `Available=False`, reason `AllocationDisabled` |
| | | `server-for-sale-without-location` | warning | `allocationPolicy: Enabled` and no `locationRef` |
| | | `discovery-stale` | warning | `Healthy=False`, reason `DiscoveryNotCurrent` |
| | | `identity-changed` | critical | `Healthy=False`, reason `IdentityChanged` |
| | | `commissioning-failed` | warning | `Prepared=False`, reason `CommissioningFailed` |
| `fleet-qualifications` | `DeviceCommissioning` | `commissioning-deadline-exceeded` | warning | `phase: Failed`, reason `DeadlineExceeded` |

`fleet-devices` evaluates only Devices with a BMC endpoint and skips Retired
ones. BMC discovery writes the Device conditions
(`internal/bmcdiscovery/status.go`). The capacity projector writes the
MachineCapacity conditions (`internal/custody/capacity.go`). That projector
reports only the first check that failed, so a server raises at most one of
the condition rules on its sale settings. The custody coordinator ends an
overdue operation `Failed` with reason `DeadlineExceeded`
(`internal/custody/coordinator.go`).

**Unknown raises nothing.** A condition with status Unknown, such as an
interrupted read that discovery will retry, never fires a rule. The fixtures
test this for both kinds.

Insight names are `fleet-<rule>-<hash>`, so `datumctl get insights` in the
provider project lists, for example, `fleet-bmc-key-unapproved-1a2b3c4d` and
`fleet-server-ready-not-for-sale-5e6f7a8b`. Messages use the staff words from
the proposal (§2). Each description ends with the same next step the Servers
page shows for that reason.

## Limits of single-object rules

The Insights controller gives a rule one object and no clock. Its CEL
environment declares only `object`, so a rule cannot call `now()` or read a
second object. That shapes four rules:

- **No ages.** The proposal asks for `server-ready-not-for-sale` after seven
  days. This rule fires as soon as the server is ready and not for sale. Staff
  snooze it when they hold a server back on purpose.
- **Discovery staleness comes from the projector.** `discovery-stale` reads
  `Healthy=False/DiscoveryNotCurrent`. The projector sets that reason when
  the last complete discovery is older than `DiscoveryMaxAge` (two hours by
  default). The rule therefore covers only servers that have sale settings.
- **A Decommissioning server can look ready.** The projector checks
  `AllocationDisabled` before `DeviceNotActive`. A retiring server whose sale
  settings are Disabled therefore raises `server-ready-not-for-sale`. Fixing
  that needs the Device's lifecycle, which the server summary carries.
- **Old qualifications keep their insight.** `commissioning-deadline-exceeded`
  targets the operation, which stays after a later qualification passes.
  Resolving the insight sticks: the controller keeps an Insight's status when
  it rewrites the spec.

`commissioning-failed` also fires when the latest qualification ran past its
deadline, because the projector reports that as `CommissioningFailed`. Such a
server raises two insights: one on its sale settings, one on the operation.

## Not in this slice

These rules need something that does not exist yet:

| Rule | Waits for |
| --- | --- |
| `capacity-without-device`, `location-disagrees-with-facility`, `retiring-but-for-sale`, a Device without a reported or planned location | A rule that reads two kinds. Move these onto the server summary (`ServerStatus`, slice 11, fleet#395) once it lands |
| `assignment-conflict`, `delivery-unknown`, `reserved-idle` | `MachineAssignment` (slice R1) |
| `import-quarantined`, `unidentified-in-server-role` | NetBox import and the Device role, both parked |
| `release-stuck`, `reclaim-refused` | A release status the rule can read without a clock; reclaim may be removed (D1b) |
| Any age threshold ("for 7 days", "stuck for an hour") | `now()` in the Insights CEL environment, or an age the server summary computes |

Once fleet#395 lands, these rules should read its reason codes instead of the
conditions on two kinds. The codes are the same strings, so the change is a
selector and a field path:

| Rule here | ServerStatus reason |
| --- | --- |
| `server-ready-not-for-sale` | `AllocationDisabled`, with stage Qualified, which also removes the retiring-server case |
| `discovery-stale` | `DiscoveryNotCurrent` |
| `identity-changed` | `IdentityChanged` |
| `commissioning-failed` | `CommissioningFailed` |
| `server-for-sale-without-location` | the summary's no-location state |

The Device rules about BMC keys and discovery should stay on Device: they
apply before a server has sale settings, and so before it has a summary.

## What has to happen before they run

1. **Milo serves `insights.miloapis.com`.** The Insights service
   (milo-os/insights) has an implementation on its `feat/initial-implementation`
   branch, and no Datum environment installs it yet. Apply
   `config/milo/insights/policies` only after it does. `config/milo` does not
   include the policies, so Fleet's CRDs and webhooks do not wait for that API.
2. **The controller reads the provider project.** InsightPolicy is
   cluster-scoped, and the controller lists the selected kind with one client
   across all namespaces. It creates each Insight in its target's namespace.
   Nobody has verified how that controller reaches Fleet records in Milo
   project control planes.
3. **Staff can read Insights.** Fleet's roles grant nothing on
   `insights.miloapis.com`. The roles come with the Insights service.

## Changing the policies

The policies are YAML in `config/milo/insights/policies`, one file per kind.
The fixtures are in `test/insight-policies/<kind>.test.yaml`. Each case gives
an object and the rules that must fire on it:

```yaml
policy: fleet-server-sale
cases:
  - name: "qualified and healthy but not for sale"
    fires:
      - server-ready-not-for-sale
    messages:
      server-ready-not-for-sale: "Server srv2-rk01-dfw3 is qualified and healthy but not for sale"
    object:
      apiVersion: metal.datumapis.com/v1alpha1
      kind: MachineCapacity
      # ...
```

Run the tests:

```console
$ go test ./test/insight-policies/
ok  	go.datum.net/fleet/test/insight-policies	0.04s
```

The test fails when:

- a policy has a field the InsightPolicy API does not have, or breaks a rule
  the Insights API server enforces at admission: rule names, severity, a CEL
  condition that does not compile or does not return a bool, a template
  expression that does not compile;
- a policy selects a kind that no Fleet CRD serves;
- a generated Insight name would exceed 63 characters, which makes the
  controller cut the hash that tells targets apart;
- a template spans lines, which the controller's `{{ }}` pattern cannot match;
- a case fires other rules than it lists, a condition or template fails on a
  case's object, or a pinned message differs;
- a rule fires on no case, or a policy has no case on which nothing fires;
- the kustomization does not list exactly the policy files.

No Insights tool ships a policy test runner, so the test carries its own
evaluator. That evaluator copies the controller's CEL environment, template
syntax and naming from milo-os/insights at commit `7c43df6`. When the
Insights API changes, update the types and functions at the top of
`test/insight-policies/policies_test.go` to match.
