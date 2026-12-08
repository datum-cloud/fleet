# MachineAssignment API examples

**Proposed contract, not a deployed API.** The synthetic examples show two
operator decisions: make one provider asset exclusive to Acme, then optionally
deliver it as a blank Machine. Neither decision requests an installation.

## Assign capacity without creating a Machine

```yaml
apiVersion: metal.datumapis.com/v1alpha1
kind: MachineAssignment
metadata:
  namespace: infra-ops
  name: acme-rack-a-07
spec:
  machineCapacityRef:
    name: rack-a-07
  projectRef:
    name: acme
```

Create this object in the **provider project**. `machineCapacityRef.name`
selects a MachineCapacity in the assignment's namespace; `projectRef.name`
identifies the beneficiary project, not a namespace. Both references are
required and immutable. The assignment is the sole public record of this
policy: no `dedicatedProjectRef` on MachineCapacity and no `MachineHandoff`.

`Assigned=True` means the shared allocator enforces exclusivity for this
capacity across classes and consumers. A stored spec alone is not proof.
Assignment does not transfer the asset, make it eligible, consume quota,
or grant use of a published class. If delivery is omitted, no Machine is
created; eligible requests from Acme can compete for this capacity normally.

## Add one delivery to the same assignment

The operator may include `delivery` at creation or add the complete block once
to the existing spec. Once present, it cannot be changed or removed. The
following is the added **spec fragment**, not a second object:

```yaml
delivery:
  namespace: apps
  machineName: database-01
  machineClassRef:
    name: standard
  machineProfileRef:
    name: general-16c-64g
  locationRef:
    name: lab
```

Resolve the namespace, class, profile and location in **Acme's project** using
the ordinary Machine placement contract. When delivery is requested up front,
exclude competing requests for this exact asset as part of enforcing the
assignment. When added later, do not preempt an existing allocation or silently
substitute another asset.

### Who can deliver, and what status proves

Require authority to assign the provider capacity and a destination-scoped
grant to create the Machine and consume quota on Acme's behalf. A provider
role alone is insufficient. Machine admission records the authenticated creator;
the service must not set that field to impersonate Acme. Retain the initiating
operator and destination grant separately for audit. The allocator rechecks both authorities, the exact
assignment, eligibility, project lifecycle, source-use permission, entitlement
and quota at commitment. Only the responsible controller writes status.

For example, this **status fragment** for generation 2 shows why an operator
must not read a successful assignment as a successful delivery:

```yaml
status:
  conditions:
    - type: Assigned
      status: "True"
      observedGeneration: 2
      lastTransitionTime: "2026-12-03T12:00:00Z"
      reason: ExclusivityEnforced
      message: Only project acme may allocate this capacity.
    - type: Delivered
      status: "False"
      observedGeneration: 2
      lastTransitionTime: "2026-12-03T12:05:00Z"
      reason: QuotaExceeded
      message: Project acme has no quota for the requested Machine.
```

Without delivery intent, report `Delivered=False` with reason `NotRequested`.
`Delivered=True` records a one-time outcome: the coordinator verified creation
of the intended Machine **and** the shared allocator's commitment of that
Machine to the exact capacity with its quota hold. It does not mean powered
on, installed, or ready. An uncertain create or commit is `Delivered=Unknown`
until reconciled, not success or permission to try another Machine.

## What Acme sees after delivery

```yaml
apiVersion: metal.datumapis.com/v1alpha1
kind: Machine
metadata:
  namespace: apps
  name: database-01
spec:
  machineClassRef:
    name: standard
  machineProfileRef:
    name: general-16c-64g
  locationRef:
    name: lab
  powerState: "Off"
```

This is an ordinary customer Machine with no physical selector, privileged
annotation, cross-project owner reference, initial installation or network
attachment. Acme controls subsequent actions under the usual [Machine
lifecycle](../machine-lifecycle/api-examples.md); the provider does not keep
reapplying this manifest.

Names are inputs, not proof of identity. Before effects, privately retain the
assignment, capacity, project and namespace incarnations, the authorized intent
and exact placement inputs. Use create-only delivery; bind the authenticated
creation to its new Machine UID before ordinary matching can select any asset.
A same-name object is a conflict unless proven to be this delivery's creation.
Never follow a replacement project or namespace, adopt an unrelated Machine,
or recreate one after customer deletion. Deletion uses normal allocation
release and verified cleanup; reusable capacity remains exclusive to Acme
until the assignment is explicitly retired. Unknown cleanup blocks reuse.
