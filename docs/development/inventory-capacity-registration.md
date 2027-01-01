# Inventory-backed capacity registration

[Implementation status](README.md) · [Inventory proposal](../proposals/fleet-management/inventory.md) · [Enrollment contract](../proposals/fleet-management/bare-metal-provisioning.md#enrollment-and-explicit-preparation)

Stage 1 registers inert, `Disabled` capacity. [Stage 2](#stage-2) lets
registered capacity be enabled, removed when orphaned, and written only by
the capacity projector, as the [commissioning
proposal](https://github.com/datum-cloud/fleet/pull/185) describes. Sections
below that describe stage 1 say where stage 2 changed them. Registration is
not hardware enrollment, preparation, allocation or verification. It supersedes the blocker-only UI
guardrail in PR140. The synthetic
name-derived Device reference, invented cleaning default, allocation checkbox,
and unrestricted frontend create helper remain removed. Existing capacity
listing and legacy values remain visible; no existing object is migrated.

## Decision: no registration ledger

An earlier revision kept a private ledger in host-cluster Secrets. Its job was
to remember Device identities after a Device was deleted, and it grew into
tombstones, incarnation fences, permanent alias retention, `Unknown` outcomes,
a mutable tail with sealed segments, signed expansion and activation, epochs
and growth limits. The user decided this was overengineering and replaced it
with the following:

1. **In-service Devices are not deleted.** A reusable ValidatingAdmissionPolicy
   component denies a Device `DELETE` unless the Device is `Retired`, its
   namespace is being deleted, or the caller is a cleanup identity that the
   deploying repository lists. No root in this repository includes it;
   deploying repositories opt in. See
   [Device lifecycle](#device-lifecycle) and
   [Device deletion protection](#device-deletion-protection).
2. **No signed activation.** The bootstrap/activation gate, `/activationz`,
   `/status`, the operator control key and ConfigMap,
   `cmd/fleet-registration-control` and signed controls are gone. The
   registration webhook is an ordinary fail-closed webhook (`failurePolicy:
   Fail`) with mutual TLS, scoped credentials and least privilege.
3. **Registration checks live objects.** The webhook keeps no state. It
   checks the live Device and capacities through the API server on every
   request.

Rationale: when in-service Devices are never deleted, the live Device list
already holds every identity the ledger used to remember, so a second store
adds failure modes without adding information. A Device leaves the list only
after someone has retired it on purpose, deleted its namespace, or deleted its
project through a configured cleanup identity. Environments
that do not include the component, such as test and synthetic environments, do
not hold real machines and do not need identity retention.

## Public contract and authority

The staff form selects an existing `Device` in `default` and keeps its UID and
resourceVersion as an immutable selection baseline. It POSTs to the provider
project's `MachineCapacity` API through the staff portal's caller-preserving
proxy. The admitted create is:

```yaml
metadata:
  name: <DeviceClaim name>
  namespace: default
  annotations:
    fleet.datumapis.com/registration-device-uid: <Device UID>
    fleet.datumapis.com/registration-device-version: <Device resourceVersion>
    fleet.datumapis.com/registration-operation: <client operation ID>
spec:
  deviceClaimRef: {name: <DeviceClaim name>}
  deviceRef: {name: selected-device}
  allocationPolicy: Disabled
  reclaimPolicy: Retain
  cleaningPolicyRef: {name: ""}
```

`spec.deviceClaimRef` names the slot, the selected Device's own
`spec.claimRef`; it is required and immutable. `spec.deviceRef` is a
name-only reference, optional and set once: capacity with no Device is
planned, must stay `Disabled`, and is never a candidate, supply, `Prepared`,
`Healthy` or `Available`. The capacity name is not authored: it is the
DeviceClaim's name, so a slot has at most one capacity, and because a Device
belongs to one claim it backs at most one capacity. All other
fields and the three annotations are unchanged. The annotations are request
preconditions and traceability, not authentication or ownership proofs. The
operation ID is no longer used for deduplication.

An empty cleaning-policy name explicitly means **unconfigured**, not a policy
named `default`, synthetic cleaning, or authorization to prepare. The CRD
permits it only while Disabled. Updates and deletes of
[every capacity](#scope-every-capacity) follow the [stage 2
rules](#stage-2) and the [planned capacity rules](#planned-capacity); stage 1
denied all of them. An update that would move
capacity out of `Disabled` while its Device is `Decommissioning` or `Retired`
is denied for that reason; the webhook first checks that the caller can read
the Device. Real policy resolution and policy-use authorization
are future prerequisites for a separately designed transition; there is no
stage-1 preparation endpoint.

`cmd/fleet-registration` serves the validating webhook. For each create of
installed capacity, one that names its Device, it:

1. requires Milo's authenticated `iam.miloapis.com/parent-*` extras naming a
   single Project in the configured provider scope, and an actor username. As
   in Kubernetes RBAC, the username identifies the actor. Its UID is optional,
   because some credentials, such as client certificates, carry none;
2. requires the `default` namespace, the exact shape above, a name equal to
   `spec.deviceClaimRef.name`, a Device, and that the Device's `claimRef` is
   that claim;
3. resolves the current Project lifetime through the root Milo client;
4. runs SubjectAccessReviews with the caller's username, UID when present,
   groups and extras for `machinecapacities.create` and named `devices.get` in
   `default`. Denials, errors and incomplete evaluations fail closed. This
   happens before the Device is read, so an unauthorized caller cannot learn
   whether a Device exists;
5. reads the Device uncached. A missing Device is denied. Its UID and
   resourceVersion must equal the annotations, it must not be deleting, and
   its [lifecycle](#device-lifecycle) must be `Active`;
6. requires both a non-placeholder serial and a canonical system UUID, and a
   complete provider host reference when one is present;
7. lists Devices and capacities in **all namespaces of every configured
   provider project** and denies when:
   - another Device shares a normalized alias (below);
   - any capacity already references this Device by name or by its UID
     annotation;
   - any capacity has unresolved physical identity, so non-conflict cannot be
     established; or
   - any capacity is backed by a Device that shares an alias.

### Provider-project scope

Step 1 is the only check that decides which project a request is judged in.
Nothing after it is limited to the provider projects on its own: `Resolve`
resolves whatever project name it is given, the webhook match conditions do
not look at the project, and the SubjectAccessReviews carry the request's own
user and extras. If step 1 let a project through, every later check would run
against that project. So a request whose project is outside
`--provider-projects` is denied before any project is resolved, any Device or
capacity is read, or any SubjectAccessReview is sent. The same holds for an
update that would leave `Disabled`. Separately, if `Resolve` returns a project
whose route name differs from the one requested, the request is denied before
that project's client is used. `internal/registration/tenancy_test.go` and
`tenancy_envtest_test.go` pin both checks with project clients and
SubjectAccessReview stubs that fail the test if they are called.

**Stage 1 did not check who called the webhook**
([#149](https://github.com/datum-cloud/fleet/issues/149)); stage 2 does, as
[Who may call the webhook](#who-may-call-the-webhook) describes. Before that
change: Any holder of a
client certificate from the webhook's client CA can post an AdmissionReview
directly and read the verdict, and a verdict can name Devices and their
lifecycle. Such a caller writes the review's user and extras itself, so the
SubjectAccessReviews do not limit it: it can claim any identity. Until #149 is
fixed, the provider-project scope check is the only thing that bounds what it
learns, and it bounds it to the configured provider projects. Treat every
certificate from that CA as read access to Device names and lifecycle across
the provider scope.

## Scope: every capacity

The webhook governs **every** MachineCapacity write, whatever the capacity's
name. The packaged webhook has one rule and no match condition or selector:

```yaml
rules:
  - apiGroups: [metal.datumapis.com]
    apiVersions: [v1alpha1]
    operations: [CREATE, UPDATE, DELETE]
    resources: [machinecapacities, machinecapacities/status]
    scope: Namespaced
```

A create or update of capacity whose name is not its DeviceClaim's name is
refused, before any project is resolved or anything is read. A delete is
judged by the [delete rules](#removing-orphaned-capacity) whatever the name.
Capacity created before capacity was named for its slot cannot be updated,
disabled or re-registered, and the capacity projector cannot write its
status; remove it before the upgrade, as
[Upgrading from Device-named capacity](#upgrading-from-device-named-capacity)
describes. Status writes are admitted only from the capacity projector.

An earlier revision routed only *inventory-backed* capacity: a create under
the derived name, or a request whose object carried a
`fleet.datumapis.com/registration-` annotation. Capacity without that marker
was governed by RBAC alone. That left a hole: capacity created under any other
name escaped every registration rule. The marker is gone; the registration
annotations remain as request preconditions and traceability.

There is no bypass for synthetic or hand-made capacity. Roots that create
capacity without registration do not install the webhook:
`config/milo-synthetic`, `config/standalone` and the multi-plane cells. Only
`config/milo` installs it.

The webhook writes nothing. Dry-run requests are evaluated like real ones
(`sideEffects: None`). Controller credentials supply reads and SAR evaluation,
not the caller's registration authority. Errors about records in another
provider project do not name them.

The webhook accepts only mutually authenticated TLS from a dedicated API-server
client CA. Do not use a broad tenant/client CA: an AdmissionReview received from
an untrusted client is not evidence of an authenticated actor.

## Planned capacity

Capacity can be created for a slot before its server arrives; see the
[planned capacity enhancement](../enhancements/planned-capacity/README.md).
Such capacity is *planned*: it names its DeviceClaim and no Device. A Device is
attached to it later by a staff update. No controller attaches a Device.

### Creating planned capacity

The admitted create has the installed shape without the Device and without
the two Device pins:

```yaml
metadata:
  name: <DeviceClaim name>
  namespace: default
  annotations:
    fleet.datumapis.com/registration-operation: <client operation ID>
spec:
  deviceClaimRef: {name: <DeviceClaim name>}
  expectedMachineProfileRef: {name: <MachineProfile name>}
  allocationPolicy: Disabled
  reclaimPolicy: Retain
  cleaningPolicyRef: {name: ""}
```

The Device UID and resourceVersion annotations pin a Device incarnation, so a
planned create must not carry them; the operation ID is the only annotation.
The pool label, `spec.locationRef`, `spec.reservedFor` and
`spec.expectedDelivery` may be set at create, as on installed capacity where
they exist. An HTTPS install target names a Device's disk and is refused. The
webhook requires the provider scope and project checks of an installed
create, then SubjectAccessReviews for `machinecapacities.create`, named
`deviceclaims.get` and named `machineprofiles.get`, and then that the
DeviceClaim exists and is not being deleted and the expected MachineProfile
exists. A read that fails refuses the create.
A create that reserves the capacity also needs the
[reserve permission](#reservation-permission).

### Attaching a Device

Attaching is an update that sets `spec.deviceRef` on planned capacity and adds
the Device UID and resourceVersion annotations, exactly as an installed create
carries them. Nothing else may change in the same write: not the pool label,
Location, reservation, release policy, allocation policy, expectations or
operation ID. The webhook runs the checks of an installed create, with
`machinecapacities.update` in place of `create`: named `devices.get`; the
Device's UID and resourceVersion equal the annotations, it is not being
deleted, it is `Active`, its identity is complete and non-placeholder, and its
`claimRef` is the capacity's claim; and the scan of the provider scope for
duplicates and Devices already backing capacity. It also requires:

- named `deviceclaims.get`, and the DeviceClaim exists and is not being
  deleted;
- the Device is of the hardware model the claim expects: its `deviceTypeRef`
  names the claim's `deviceTypeRef`. A Device that names no DeviceType does
  not match. Staff accept a substitute by correcting the claim;
- the Device is the only candidate at the claim: no other Device recorded at
  the claim is identified, not `Retired` and not being deleted.

The capacity projector uses these rules, and the identity rule of registration,
for the `Delivered` condition. A slot whose one Device is the right model but
lacks a serial, a system UUID or part of its provider host reference reports
`IdentityIncomplete`, not `Arrived`, and the message names what is missing. The
condition does not check the Device's lifecycle or search for duplicate
identities; attaching does. Two attaches
of one capacity race on its resourceVersion: one persists, the other gets a
conflict, and a retry is refused because the Device is already attached.

### What may change, and when

| Field | Planned | At attach | Attached |
| --- | --- | --- | --- |
| `deviceClaimRef`, `reclaimPolicy`, labels other than the pool, owners, finalizers | never | never | never |
| `deviceRef` | unset | set | never (CRD rule and webhook) |
| Device UID and resourceVersion annotations | absent | added | never |
| Operation annotation | never | never | never |
| `allocationPolicy` | `Disabled` only | unchanged | [stage 2 rules](#enabling-registered-capacity) |
| `cleaningPolicyRef`, pool label | freely | unchanged | stage 2 rules |
| `locationRef` | freely | unchanged | freely |
| `reservedFor`, `reservationReleasePolicy` | with the [reserve permission](#reservation-permission) | unchanged | with the reserve permission |
| `httpsInstall` | must be unset | unchanged | freely |
| `adoption` | must be unset | unchanged | [adoption rules](#adoption), with the reserve permission; never while an allocation holds the capacity |
| `expectedMachineProfileRef` | changes to an existing profile; never cleared | unchanged | never |
| `expectedDelivery` | freely | unchanged | never |

Reserving planned capacity is the same write as reserving installed capacity;
the CRD checks the tenant kind. Planned capacity is deleted under the delete
rules: it is always `Disabled` and has no Device to read, so it is removed
whenever no allocation names it. While it is reserved, that also needs the
[reserve permission](#reservation-permission).

### Adoption

`spec.adoption` marks a reserved server that already runs its project's
workload; see [Adopted capacity](device-custody.md#adopted-capacity). It is
never set at registration or by the attach update. On attached capacity:

- While it is set, the capacity is `Disabled` and its reservation release
  policy is `Retain`. The CRD and the webhook both check this, so adopted
  capacity cannot be put on sale.
- Setting or changing it, or moving the reservation of capacity that has
  it, needs `reservedFor` to name a Project, declared CPU architecture,
  cores and memory, a cleaning policy that resolves, the caller's update
  and [reserve](#reservation-permission) permissions on the capacity and read
  permission on its Device, the
  registered Device incarnation `Active` with complete identity, and no
  allocation that ever adopted that Device incarnation.
- Setting, changing or clearing it is refused while an allocation that is
  not `Released` names the capacity. Clearing or moving the reservation is
  still admitted then: the bound Machine keeps its server.

### Reservation permission

`metal.datumapis.com/machinecapacities.reserve` is the permission to decide
which consumer a server is reserved for. The role
`metal.datumapis.com-capacity-reserver`, installed by `config/milo` with the
other Metal roles, grants it and nothing else. `metal.datumapis.com-provider`
does not include it.

The registration webhook asks for it, for the caller and in the capacity's
project, when a write:

- sets, changes or clears `spec.reservedFor`;
- changes `spec.reservationReleasePolicy` between `Retain` and `Reclaim`. A
  missing value means `Retain`, so the default the CRD writes is no change;
- sets, changes or clears `spec.adoption`. An adoption hands the server, with
  the workload on it, to the project in `reservedFor`, so it is the same
  decision.

A create that sets `reservedFor` or `Reclaim` needs it too, beside
`machinecapacities.create`; it is reviewed without a name. So does a delete of
capacity that carries `reservedFor` or `adoption`, beside
`machinecapacities.delete`, because it ends the reservation. The review comes
before the webhook reads a Device, a DeviceClaim, a policy or an allocation. A
review that is denied, fails or cannot be completed refuses the write.

No other write asks for it: enabling, disabling, the pool, the Location, the
cleaning policy, the install target, attaching a Device to reserved planned
capacity, deleting unreserved capacity, or an update that repeats the stored
reservation. Capacity that is
already reserved stays as it is. No Fleet service needs the permission. The
capacity projector writes only status, and the webhook refuses every other
capacity write by it or by the manager.

**Project and namespace cleanup** has no exemption. Milo's controller manager
deletes the capacities of a deleted project, and those of a deleting
namespace. It passes this review as it passes the one for `delete` when its
identity is in `system:masters`, which the API server allows every verb. If
yours has narrower grants, give it `machinecapacities.reserve` too, or its
delete stops at the first reserved capacity. The
[other delete rules](#removing-orphaned-capacity) apply to cleanup as before.

**Before you install a release that enforces this**, in this order:

1. Install a release that ships the permission and the role on the Milo root.
2. Bind the role to the group of staff who decide reservations, on every
   provider project. They also need `metal.datumapis.com-provider` there,
   because the role grants no read or write of its own. Give it as well to any
   automation of your own that writes reservations.
3. Confirm that a member holds it, as that member, in the provider project:

   ```sh
   kubectl auth can-i reserve machinecapacities.metal.datumapis.com -n default
   ```

Without the binding, every reservation change, and every delete of reserved
capacity, is refused, and nothing else
changes: reserved servers stay reserved, and Machines keep running. Bind the
role to recover; no restart is needed.

### DeviceClaim deletion

A second webhook in the same configuration matches every DeviceClaim `DELETE`
and refuses it while a MachineCapacity in the claim's namespace names the
claim. It refuses a delete from a project outside the provider scope, and a
delete when the capacities cannot be listed. It needs no SubjectAccessReview:
the capacity it names has the claim's own name. Delete the capacity first.

It has the one exemption [Device deletion protection](#device-deletion-protection)
grants for teardown: a delete in a namespace that is being deleted is
admitted without reading the capacities, so namespace deletion finishes.
The guard reads the namespace with the service's credentials; a namespace it
cannot read refuses the delete. Like the Device policy, it gives garbage
collection no exemption of its own, and it has no cleanup-identity exemption,
so Milo's project cleanup, which deletes the contents of `default` without
marking the namespace, is refused for a claim that capacity still names.

The guard and a planned create are separate reads, so a claim deleted at the
moment its capacity is created can leave capacity naming a missing claim. Such
capacity cannot be attached, because attaching reads the claim, and it can be
deleted.

### DeviceClaim hardware model

A third webhook in the same configuration checks the hardware model a
DeviceClaim names. A match condition routes every claim `CREATE` and every
`UPDATE` that changes `spec.deviceTypeRef`, and nothing else, so an outage
blocks only those writes. The service refuses the write from a project outside
the provider scope, when the DeviceType does not exist in the claim's
namespace or is being deleted, when it cannot read the DeviceType, and when a
`RackUnits` placement's `height` differs from the model's
`modelShape.heightUnits`. A model with no recorded height fits any span. It
reads the DeviceType with the service's credentials and needs no
SubjectAccessReview: the answer says only whether a model the caller named
exists and fits. See
[physical inventory](../operations/physical-inventory.md#writers-and-validation).

### Commissioning plans

The service also guards `DeviceCommissioningPlan` creates and deletes at
`/validate-commissioning-plan`, so that none takes a qualified server off sale
by accident. [Device custody](device-custody.md#commissioning) has the rules.
The webhook is **opt-in**: `config/components/commissioning-plan-admission`
registers it, and no root includes that component.

Bind first, then register. The guard reads with the service's own project
identity, and `config/components/device-operations` ships everything it reads
as one Role, `fleet.datumapis.com-commissioning-plan-guard`:

| Resource | Verb |
| --- | --- |
| `devicecommissioningplans.fleet.datumapis.com` | `list` |
| `devicecommissionings.fleet.datumapis.com` | `list` |
| `devices.fleet.datumapis.com` | `list` |
| `machineallocations.metal.datumapis.com` | `list` |
| `namespaces` | `get` |

1. Bind the Role to the identity on every project in `--provider-projects`.
   `config/milo` installs the Role, and nothing binds it: the binding names an
   environment's own identity and project.
2. Then register the webhook. It is a component of its own so that the binding
   can come first.

A new provider project does not get the Role by itself. Bind it there before you
add the project to `--provider-projects`. Until then, every plan create and
delete in that project is refused. A binding on all projects would also cover
customers' projects, which the guard never reads.

An identity that Milo's IAM cannot bind, such as a certificate with no
ServiceAccount UID, needs the same verbs from Kubernetes RBAC instead.

The Role is separate from the service's other reads
([environment-owned inputs](#production-packaging-and-rollout)), which no Role
here covers. An environment without the guard therefore grants nothing for it.

While a `list` is missing, every plan create is refused, and every delete
outside a namespace that is being deleted. A missing `namespaces` `get`
refuses only deletes. The refusal and the service's log both name the missing
permission. The webhook fails closed, so an unreachable service refuses every
plan create and delete.

## Physical identity and duplicates

Aliases are the digests of the normalized serial, system UUID and, when
present, provider host system/type/ID tuple. Normalization trims and lowercases
values. A shared alias between two Devices, including inconsistent
serial/UUID pairs, is ambiguous: registration is denied for both until a person
resolves the duplicate. Neither is merged or adopted. MAC addresses, BMC
endpoints, installation claims, rack placement and asset tags are not chassis
identifiers in this stage.

This is **not universal physical deduplication** or proof of real hardware
identity. Hardware outside the provider scope or absent from inventory cannot
be compared. Recording identity does not establish physical verification or
ownership.

### One capacity per Device

Two creates for the same slot carry the same derived name, so the API server
rejects the second with `AlreadyExists` even when both pass admission
concurrently. A Device is admitted only on the capacity of its own claim. The
webhook also refuses a Device that any other capacity already references, by
name or by its UID annotation. A replacement Device created under a deleted
Device's name is refused too, because the old capacity still references that
name.

### The documented duplicate race

The duplicate check is a point-in-time list. It does not close this race:

- Device A is being registered while Device B, which shares A's serial, is
  being created. If B is not yet visible when A's registration lists Devices,
  A's capacity is admitted.

No reservation store closes this, by decision. The consequences are bounded:

- B can never be registered, because A now exists and shares its alias.
- In stage 1, A's capacity was `Disabled`, and the webhook denied every
  update of inventory-backed capacity, so it could never become available.
- The staff registration form lists every Device and marks each one that
  shares an alias with another as **Conflicting**, so both A and B show the
  conflict until a person resolves it.
- Any future transition that enables capacity must recheck duplicates against
  live Devices at that time.

**In stage 1 this race was open, and it blocked stage 2.** Stage 2 makes it
harmless rather than closing it; see [The duplicate race](#the-duplicate-race). The bounds above hold only while
inventory-backed capacity stays `Disabled`. Allocation must not be enabled for
inventory-backed capacity, by the webhook allowing an update out of
`Disabled` or by any other path, until this race is closed. A recheck at
enable time narrows the window but does not close it, because a duplicate
Device can still appear after the recheck.

Two registrations racing for two already-existing Devices that share an alias
both fail, because each sees the other Device. Device status has no writer
today, so there is no server-side eligibility condition to set; reporting
conflicts through Device status is a follow-up.

## Device lifecycle

`Device.spec.lifecycle` records whether the asset is in service. It is part of
spec, so the inventory editor role, which can update Devices, can set it; no
extra RBAC exists.

| Value | Meaning |
| --- | --- |
| `Active` | In service. The CRD default when the field is unset. |
| `Decommissioning` | Leaving service. Can return to `Active`. |
| `Retired` | Out of service. Terminal. |

The CRD enforces transitions with transition rules (`oldSelf`) on `spec`:

- `Active` to `Decommissioning`, `Decommissioning` to `Active`, and
  `Decommissioning` to `Retired` are allowed. Leaving the value unchanged is
  always allowed.
- `Active` to `Retired` is rejected: move the Device to `Decommissioning`
  first.
- Nothing leaves `Retired`. Removing the field defaults it to `Active`, so
  that is rejected too.

The rules apply to updates only; a Device may be created in any lifecycle, for
example to record hardware that is already out of service. Other spec edits to
a Retired Device are still subject only to the existing rules.

Registration semantics, enforced by the registration webhook:

- Only an `Active` Device can get new capacity.
- Capacity whose Device is `Decommissioning` or `Retired` cannot leave
  `Disabled`. Stage 2 enforces this when it enables capacity.
- A Retired Device still takes part in the duplicate-identity check for as
  long as it exists. Deleting it removes its identity from that check.

Lifecycle is a record, not an effect. Moving a Device changes no capacity,
allocation, provider or network state.

## Device deletion protection

`config/components/device-deletion-protection` is a reusable Kustomize
component with a ValidatingAdmissionPolicy and binding named
`fleet-device-deletion-protection`. It matches every `DELETE` on
`devices.fleet.datumapis.com` (all versions, all namespaces) and admits it only
when:

1. the Device's namespace is being deleted: the policy's `namespaceObject`
   has `metadata.deletionTimestamp` set. A missing namespace object does not
   match;
2. the Device being deleted (`oldObject`) has `spec.lifecycle: Retired`; or
3. the request's `userInfo.username` is listed exactly in the
   `cleanupUsernames` key of the binding's parameter ConfigMap. The policy's
   `paramKind` is core `v1` `ConfigMap`. This exception is off as shipped; see
   [Cleanup identity](#cleanup-identity).

Every other `DELETE` is denied with reason `Forbidden` (HTTP 403). The message
lists the three ways a delete is allowed and says to move the Device to
`Decommissioning`, then `Retired`, first. The policy uses
`failurePolicy: Fail` and the binding `validationActions: [Deny]`, so an
evaluation error also denies.

- **Who includes it.** No root in this repository renders the policy.
  Production-specific configuration lives in the deploying repository, which
  adds the component to the root it applies to the Milo control plane. Devices
  are stored and admitted there: `config/components/inventory` registers the
  CRD in Milo, and records live in provider projects. Management-cluster host
  overlays have no Device CRD. Like the registration webhook, the policy relies
  on Milo running its root admission policies for project-routed requests
  (pinned Milo `v0.36.9` enables the `ValidatingAdmissionPolicy` plugin).
  Confirm this on the deployed Milo before relying on it.
- **Validation.** `hack/validate-overlay-isolation.sh` renders the component
  on its own and fails unless it is exactly this policy: the same name,
  expression, a `paramKind` of exactly core `v1` `ConfigMap`,
  `failurePolicy: Fail`, `Deny` only, no `paramRef` on the binding, and no
  match conditions, selectors, exclusions or variables. Because the expression
  is compared exactly, the validator rejects wildcard or prefix username
  matching, a group-based exemption, a null `params` treated as allow-all, a
  dropped empty-username guard and an always-true clause. It also rejects a
  `paramRef` in the component, including one with
  `parameterNotFoundAction: Allow`: deploying repositories add the `paramRef`.
  It fails if any root in this repository renders the policy, under its own
  name or another, and if the inventory component exists without this
  component.
- **The cleanup identity is the only subject exemption.** Apart from exact
  usernames in the deploying repository's ConfigMap, the policy does not look
  at the request's user, group or service account. Cluster administrators are
  held to the same rule. Anyone able to delete or edit the binding, or to write
  the parameter ConfigMap, is outside the guarantee.
- **deletecollection, garbage collection and finalizers.** The API server
  admits each object of a collection delete individually as a `DELETE`, so a
  collection delete that reaches a Device that is not Retired is denied and
  leaves that Device in place. Retired Devices and other objects it reached
  first may already be gone; it may also stop before reaching every Retired
  Device, so repeat the delete per Device. Owner-reference cascades issue
  the same `DELETE`. A denied Device gets no deletion timestamp, so its
  finalizers never run.
- **Namespace deletion is the escape hatch.** Deleting a namespace is a
  privileged act. Once the namespace has a deletion timestamp, the namespace
  controller's Device deletions are admitted, so the namespace finishes
  terminating and takes its Devices with it, whatever their lifecycle. Their
  identities leave the duplicate check. The policy reads the namespace from the
  API server's namespace cache, which observes the deletion mark shortly after
  it is set.
- **Project deletion.** In pinned Milo `v0.36.9`, project purge
  (`internal/controllers/projectpurge`) first issues a collection delete for
  every namespaced resource in every namespace, `default` included, and only
  then deletes the namespaces. It never deletes `default`, which it drains in
  place. In that first phase no namespace is marked yet, so the
  deleting-namespace exception never applies, and a denied collection delete
  aborts the purge before it deletes any namespace. The purge runs as the Milo
  controller-manager's own identity against the project's control plane.
  - With the [cleanup identity](#cleanup-identity) configured to list that
    username, the purge's collection deletes are admitted whatever the
    Devices' lifecycle, and project teardown completes.
  - Without it, a project that holds a Device that is not Retired does not
    finish purging while the component is installed. Retire every Device
    first.

  This comes from reading the pinned Milo source and from the envtest
  simulation below, not from a live Milo test.
- **Capacity is not deleted with its Device.** The registration webhook
  admits the delete of registered capacity only once it is `Disabled` and its
  Device is gone or Retired, so a namespace or project teardown that removes
  Devices still stops at enabled capacity; see the next section.

### Cleanup identity

The cleanup identity is a stopgap. Milo's project cleanup deletes namespaced
resources before it marks any namespace for deletion, and it never deletes
`default`, so the namespace exception cannot cover project teardown. Milo
should mark every namespace it purges, `default` included, before deleting
its contents. The policy can then rely on that namespace signal and drop the
subject exemption.

The binding ships without a `paramRef`. The policy then evaluates with
`params == null`, the third exception is off, and only the namespace and
Retired exceptions apply. A policy that declares `paramKind` does not need a
`paramRef` on its binding: Kubernetes evaluates such a binding with a null
`params` and no error. The envtest suite confirms this on Kubernetes 1.37.0.

A deploying repository turns the exception on in the root it applies to Milo:

1. Add a ConfigMap with a `cleanupUsernames` key that lists the usernames, one
   per line or separated by commas. Entries are trimmed and empty entries are
   ignored. Matching is exact and case-sensitive. Groups, prefixes and
   wildcards never match, and an empty username never matches. List only the
   identity that runs project cleanup: in pinned Milo, the controller-manager's
   base identity.
2. Patch the binding with a `paramRef` that names that ConfigMap, sets its
   `namespace` explicitly, and sets `parameterNotFoundAction: Deny`. Without
   an explicit namespace, the API server looks for the ConfigMap in the
   Device's own namespace.

A synthetic example, rendered with `kustomize build`:

```yaml
# kustomization.yaml in the deploying repository's Milo root. The component
# path stands in for however that repository vendors or references Fleet.
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
components:
  - ../fleet/config/components/device-deletion-protection
resources:
  - device-cleanup-identity.yaml
patches:
  - target:
      group: admissionregistration.k8s.io
      kind: ValidatingAdmissionPolicyBinding
      name: fleet-device-deletion-protection
    patch: |-
      - op: add
        path: /spec/paramRef
        value:
          name: fleet-device-cleanup
          namespace: example-system
          parameterNotFoundAction: Deny
---
# device-cleanup-identity.yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: fleet-device-cleanup
  namespace: example-system
data:
  cleanupUsernames: |
    system:serviceaccount:example-system:example-controller-manager
```

Consequences to plan for:

- **A missing ConfigMap denies every Device delete.** With
  `parameterNotFoundAction: Deny`, a `paramRef` whose ConfigMap does not exist
  denies every Device `DELETE`. That includes a Retired Device, a Device in a
  deleting namespace and the listed identity's deletes, so namespace and
  project teardown stop until the ConfigMap exists. This is the fail-closed
  behaviour: an absent or deleted ConfigMap never widens who may delete. The
  API server reports it as `422 Invalid` with the message ``no params found
  for policy binding with `Deny` parameterNotFoundAction``, not as the
  policy's 403. Apply the ConfigMap with the patch, or before it. Never use
  `parameterNotFoundAction: Allow`: a missing ConfigMap would then skip the
  policy and admit every Device `DELETE`.
- **Impersonation grants the exemption.** Anyone allowed to impersonate a
  listed username is admitted as that username and can delete any Device.
  Ordinary RBAC on `impersonate` applies. List only the cleanup controller's
  identity, and restrict impersonation of it, and writes to the ConfigMap and
  the binding, as tightly as the controller itself.
- **Where the ConfigMap lives in Milo.** The admission plugin reads the
  ConfigMap through its informers. In pinned Milo `v0.36.9` those informers
  run against the root control plane, not a project, so the ConfigMap belongs
  in the root. This is inferred from the Milo source, as is the policy's use of
  Milo's root admission for project-routed requests. Confirm on the deployed
  Milo that the cleanup identity admits a project purge before relying on it.

### Deleting a Device

Deleting a Device that backs capacity, whether it is Retired, its namespace is
being deleted, or the component is not installed, leaves the capacity in
place, still `Disabled`. It cannot be enabled, because enabling needs its
Device. No owner reference links the two: the webhook rejects owner
references on registration and on every later update. Stage 2 lets a person
remove it; see [Removing orphaned capacity](#removing-orphaned-capacity).

The deletion policy narrows when this happens but does not prevent it: a
Retired Device, a Device in a deleting namespace, and a delete by a cleanup
identity are all still admitted. No root in this repository installs the
policy, so in an environment built from these roots alone any authorized
caller can delete a Device, including one that a registration checked just
before its capacity was admitted.

The resulting orphaned capacity is in this state:

- It stays `Disabled`: an update out of `Disabled` is denied with `its Device
  does not exist`. In stage 1 it was also immutable and could not be
  deleted.
- It keeps its Device UID annotation and its `spec.deviceRef` name. A
  replacement Device created under the same name cannot register, because
  the capacity already references that name.
- Its Device reference no longer resolves, so it has unresolved physical
  identity. Registration denies **every** create in the provider scope while
  such capacity exists, not only the same-name replacement, with
  `capacity default/<name> has unresolved physical identity`.
  `TestOrphanedCapacityBlocksUnrelatedRegistration` pins this.

Stage 2 removes such capacity directly: see [Removing orphaned
capacity](#removing-orphaned-capacity). The stage-1 remediation, still valid:

1. Re-record the deleted machine as a Device under its **old name**, with its
   original serial and system UUID, created directly in `Retired` (a Device
   may be created in any lifecycle). The capacity's reference resolves again,
   so other Devices can register. The Retired Device cannot register, the
   capacity stays `Disabled`, and the machine's identity is back in the
   duplicate check. The same test pins this.
2. Register the real replacement machine under a **new** Device name. The old
   name stays bound to the old capacity.
3. Where the deletion policy is installed, do not delete the re-recorded
   Retired Device: the policy admits that delete, and the capacity would be
   orphaned again.

In stage 1 nothing could remove the orphaned capacity itself while the
webhook was installed.

## Production packaging and rollout

- `config/milo` includes the mandatory fail-closed registration webhook
  (`config/components/registration-admission`). Its one entry matches
  capacity create, update and delete, and capacity status writes, in every
  namespace, with no match condition or selectors; see
  [Scope: every capacity](#scope-every-capacity). Its second entry matches
  DeviceClaim deletes; see [DeviceClaim deletion](#deviceclaim-deletion). Its
  third matches DeviceClaim creates and the updates that change the claim's
  hardware model; see [DeviceClaim hardware model](#deviceclaim-hardware-model).
  An unreachable service blocks every capacity write, including the
  projector's status writes, every DeviceClaim delete, and those DeviceClaim
  writes, and nothing else: Device, other DeviceClaim, namespace and Project
  writes do not pass through the registration webhook.
- Capacity status writes stay fail closed on purpose: the check is what makes
  the projector the only writer of capacity status, and a check that failed
  open would let any identity that may write status mark capacity available
  during an outage. During an outage the projector's writes are refused and
  its passes report errors, so capacity status stops updating and the
  projector logs the refusals. Nothing is lost: each pass re-derives status
  from live state and writes what differs, so status catches up on its own
  within a pass or two of the service returning. Allocation does not read
  capacity status; it re-evaluates each candidate from live Device and
  custody state, so stale status does not cause a wrong allocation.
- Fleet's own service identities cannot create, change or delete capacity,
  though the manager's Milo identity inherits the provider role. The
  registration service refuses them by username: the projector usernames in
  `--capacity-projectors` and the manager username in `--machine-power-writer`.
  Without `--machine-power-writer` the manager is not recognised here, so set
  it wherever capacity registration is enforced. Staff identities are
  unaffected.
- `config/milo` also includes the fail-closed
  [Machine power webhook](device-custody.md#machine-power) on the same
  service. It matches only Machine status writes that change `status.power`,
  so an unreachable service also blocks power changes, and no other Machine
  write.
- The same server serves the creator webhook for Device operations. Its
  `--client-identities` pin applies to the whole listener, so to every
  webhook the server hosts, and until an environment sets the
  real API-server identities, the base manifest's placeholder refuses every
  caller: no capacity registration and no operation create succeeds. `args`
  is a list, so an overlay replaces it as a whole.
- No root in this repository includes Device deletion protection. A
  deploying repository adds `config/components/device-deletion-protection` to
  the root it applies to Milo when it must keep in-service Devices.
- `config/overlays/management-plane` includes a separate two-replica
  registration Deployment and TLS Service. The pod does not mount a service
  account token and has no host RBAC. It does not enable production lifecycle
  handlers.
- The synthetic staging overlay excludes the registration workload; pair it
  with `config/milo-synthetic`, which installs neither the webhook nor the
  deletion policy. Never use synthetic roots in production.
- The handler trusts parent context from Milo's admission extras. In pinned
  Milo `v0.36.9`, `ProjectRouterWithRequestInfo` establishes the project from
  the routed path and `ProjectContextAuthorizationDecorator` overwrites the
  parent extras before authorization and admission. The pinned filter
  regression verifies that conflicting caller extras are overwritten while
  actor identity is preserved, and that nested Organization/User contexts do
  not present as a Project. Only a singleton
  `Project`/`resourcemanager.miloapis.com` context is accepted.
- Every capacity write fails closed. A root that must write capacity
  without registration does not include the component.

Environment-owned inputs, none of which this repository supplies:

1. Keep the existing `fleet-manager-config` authority and discovery paths.
   Supply `fleet-registration-milo-kubeconfig` (Project reads) and
   `fleet-registration-project-kubeconfig` (Device and capacity get/list
   across the complete provider scope, DeviceClaim, DeviceType,
   MachineProfile, CleaningPolicy and Namespace get, and SubjectAccessReview
   create). Without DeviceType get, every DeviceClaim create is refused. The
   opt-in [plan guard](#commissioning-plans) needs its own Role bound to the
   project identity as well. The service needs no public writes, allocation
   writes or provider credentials.
2. Supply `fleet-registration-tls` with `tls.crt`, `tls.key` and a dedicated
   `client-ca.crt`. Configure Milo's admission webhook client with an
   API-server client certificate signed by that CA, patch the webhook URL for
   reachability, and set `clientConfig.caBundle` to the serving CA. Do the
   same for the Machine power webhook, or every power change fails closed,
   for the Machine protection webhook, or no deleted Machine finishes deleting,
   and for the three webhooks in `fleet-asset-note-author`, or every note
   create and edit fails closed and every note delete is recorded in Activity
   without naming its record ([asset notes](asset-notes.md#where-it-ships)).
   The opt-in [plan guard](#commissioning-plans) needs the same, or every plan
   create and delete is refused. So does the opt-in
   [Installation status webhook](device-custody.md#the-one-writer-of-installation-status),
   or no Installation status is written and no new installation starts.
3. Keep `--provider-projects` equal to the complete provider scope. Set
   `--client-identities` to the subjects of the API-server webhook client
   certificates, and `--capacity-projectors` to the capacity projector's
   username. The service does not start without a projector username, or with
   the base manifest's placeholder. The projector writes status through the
   provider project, so its requests carry the project context the webhook
   requires.
   Before a power projector runs against the root, set `--machine-power-writer`
   to the username Milo reports for the manager in a routed project request.
   A mismatch refuses every power change and every removal of the
   [Machine protection finalizer](device-custody.md#machine-deletion-and-protection),
   so set it before the manager releases Machines against the root.
4. Decide whether the Milo root you apply includes
   `config/components/device-deletion-protection`. With it, the only Device
   deletes admitted are of Retired Devices, of Devices in a deleting namespace,
   and by a configured [cleanup identity](#cleanup-identity); without it, any
   authorized caller can delete a Device. If you include it, configure the
   cleanup identity, or project deletion stays blocked until every Device in
   the project is Retired.
5. Before rolling out the UI, verify caller-preserving project routing, named
   Device read denial, registration denial, capacity mutation denial, TLS
   rejection, Device deletion denial where installed, lifecycle transitions, and duplicate handling
   in the target environment. This change performs **no live writes or
   deployment**, so it does not claim those checks.

### Leftover ledger objects

Removing the ledger deletes nothing that the ledger service or its operator
created at runtime. GitOps prune removes only what the old manifests applied.
The ledger revisions created these objects on the host cluster:

| Object | Namespace | Created by | Removed by prune |
| --- | --- | --- | --- |
| Secret `fleet-capacity-registration-v1` (the ledger root) | `fleet-system-private` | the operator, once, at bootstrap | no |
| Immutable Secrets `fleet-registration-segment-<digest>-<NN>` (sealed segments) | `fleet-system-private` | the registration service, on expansion | no |
| ConfigMap `fleet-registration-control` (`public.pem`, `request.json`) | `fleet-system` | the environment owner | only if the owner applied it with GitOps and has stopped |
| ValidatingAdmissionPolicies and bindings `fleet-registration-ledger-protection` and `fleet-registration-namespace-protection` | cluster | `config/base/registration` | yes |
| Role and RoleBinding `fleet-registration-ledger` | `fleet-system-private` | `config/base/registration` | yes |

Remove the Secrets and the ConfigMap by hand. The current service never reads
them, and they hold Device identity digests, project names and signed control
requests that no longer protect anything. If you want a record of the
identities the ledger retained, export the Secrets to private storage outside
Git first. After the Device custody cutover nothing keeps records in the
`fleet-system-private` namespace, so delete it as the last step of [moving
from the Secret-backed staging](../../config/README.md#moving-from-the-secret-backed-staging).

Delete in this order, on the host cluster, after the current registration
release is running and no older registration pod remains:

```sh
# 1. The retention policies must be gone, or they deny the Secret delete.
kubectl get validatingadmissionpolicybindings \
  fleet-registration-ledger-protection fleet-registration-namespace-protection
# Expect NotFound for both. If either exists, prune did not run; fix that
# first rather than deleting the policies by hand.

# 2. The ledger root and its segments.
kubectl -n fleet-system-private delete secret fleet-capacity-registration-v1 --ignore-not-found
kubectl -n fleet-system-private get secrets -o name \
  | grep '^secret/fleet-registration-segment-' \
  | xargs -r kubectl -n fleet-system-private delete

# 3. The control ConfigMap, after removing it from the environment overlay.
kubectl -n fleet-system delete configmap fleet-registration-control --ignore-not-found
```

Environments that never deployed the registration service have none of these
objects and nothing to clean.

### Upgrading from Device-named capacity

Before this release, capacity was named for its Device and named no
DeviceClaim. There is no migration. After the upgrade such capacity cannot be
updated, so it cannot be disabled; it cannot be registered again, because the
scan finds the Device already backing it; and the capacity projector cannot
write its status, because the new schema requires a DeviceClaim and its
immutability rule cannot be evaluated on an object that lacks one. Deleting
such an object is still possible, because schema validation does not run on
delete.

Remove that capacity **before** the upgrade, under the rules still running,
and register it again after. For each capacity, in order:

1. Disable the capacity. Disabling is always admitted, and it stops a new
   Machine from taking the server during the steps that follow.
2. If a Machine is bound to the server, its owner deletes the Machine and
   Fleet releases it: the server is cleaned under its cleaning policy and the
   allocation reaches `Released`. The delete rules refuse capacity that an
   allocation still holds, so a customer cannot keep a server across the
   upgrade.
3. Move its Device to `Decommissioning`, then `Retired`. The delete rules
   refuse capacity whose Device is still in service; where Device deletion
   protection is not installed, deleting the Device also satisfies them.
4. Delete the capacity.
5. Delete the `Retired` Device. `Retired` is terminal, and a Device that
   exists keeps its identity in the duplicate check, so the server could not
   be recorded again while it remains.

After the upgrade, record each server's Device again at its DeviceClaim,
register capacity for the slot, which takes the claim's name, and configure
and enable it as for any new capacity.

Before taking the release, list the capacity that has no slot. Run this
read-only command against the provider project, with the old release still
running, and expect every capacity it lists to be removed by the steps above;
after the upgrade, an empty list means nothing was left behind:

```sh
kubectl get machinecapacities.metal.datumapis.com -A -o json | jq -r \
  '.items[] | select((.spec.deviceClaimRef.name // "") == "") | .metadata.namespace + "/" + .metadata.name'
```

The new release also reports it. When the set of capacity that names no
DeviceClaim changes, the projector logs one error line, `MachineCapacity
predates the slot model and is never sold; delete it and register the server
again`, with the namespace and the capacity names. The manager also keeps the
gauge `fleet_machinecapacity_without_slot`, the number of such objects as of
the last projection pass. The packaged manager serves no metrics endpoint, so
the log line is the signal unless a deployment exposes one.

Such capacity is never sold: it is never allocated from, never counted as
available supply, and a reservation on it grants no offering, even while it
is `Enabled` and names a healthy Device. Its status is not corrected. The API
server refuses a write to an object that fails the schema, so the conditions
stored before the upgrade stay, and a view that reads them can still show the
capacity as available. A Machine already bound to such capacity keeps
running and can be released; only new allocation is refused.

If capacity was left behind, a cluster administrator removes it. Leftover
capacity that is `Enabled` is no longer sold after the upgrade, but it still
cannot be disabled, so it stays in the count until it is deleted. Capacity
that is `Disabled`, whose Device is gone or `Retired`, and that no allocation
holds is still deleted under the delete rules. Any other leftover needs the
registration webhook configuration absent, because the webhook fails closed:
pause whatever applies it, delete the configuration, delete the leftover
capacity, and apply the configuration again at once. Every capacity write is
unchecked while it is absent. Do not remove capacity this way while an
allocation that is not `Released` names it; release that Machine first.

## Stage 2

Stage 1 kept registered capacity `Disabled` until three blockers closed. Stage
2 closes each, and lets capacity be enabled. It is **implemented**, and
verified by tests against a real API server behind the packaged webhook
(`TestStageTwoEnablesRegisteredCapacity`) and by handler tests.

### Enabling registered capacity

The webhook admits an update of capacity with a Device attached that changes
only `spec.allocationPolicy`, `spec.cleaningPolicyRef`, the
`fleet.datumapis.com/capacity-pool` label, `spec.locationRef`,
`spec.reservedFor`, `spec.reservationReleasePolicy` and `spec.httpsInstall`.
It also admits the `fleet.datumapis.com/change-reason` annotation, beside any
of those changes or alone: it describes the request for the activity record
and grants nothing. Every other change, including the Device, the
expectations, the registration annotations and other labels and annotations,
is denied. Planned capacity and the attach follow
[their own rules](#what-may-change-and-when).

- While the capacity is `Disabled`, the first three fields change freely.
- While it is `Enabled`, the only permitted change to them is to `Disabled`.
- `spec.reservedFor` and `spec.reservationReleasePolicy` change in either
  state, together or apart. They decide which consumer may hold the server
  and change nothing about the server. See
  [Reserved capacity](device-custody.md#reserved-capacity-and-allocation-only-binding).
- `spec.locationRef` also changes in either state, and may be set at
  registration. It names the Location the server is in. Capacity without a
  Location is never allocated, so a provider sets it before a Machine can be
  placed on the server. See
  [Capacity Location](device-custody.md#capacity-location).
- Moving to `Enabled` requires, at the time of the update: the caller's
  `update` permission on the capacity and `get` on its Device; the annotated
  Device incarnation, `Active`, not deleting, and still recording a complete,
  non-placeholder identity; a pool label; a cleaning policy that resolves;
  and no other Device in the provider scope, Retired ones included, that
  shares an identity alias.
- An update that changes none of the three fields, such as an unchanged
  apply, is admitted.

Enabling does not require commissioning. The capacity projector offers the
capacity only once it is `Prepared` and `Healthy`.

**The pool label.** The capacity operator sets the pool label at registration
or while the capacity is `Disabled`. It is frozen while the capacity is
`Enabled`, so a MachineClass never gains or loses capacity without the
capacity being disabled first.

**The cleaning policy.** The webhook resolves the policy name through a
resolver that returns a digest, `ErrUnresolved`, or another error. The webhook reads the named CleaningPolicy with its provider-project client in the
capacity namespace and validates the spec. Missing or invalid policy denies enablement;
a failed read is not evidence of a usable policy. The allocator separately pins the
policy it reads at allocation time.

### The duplicate race

The race in [The documented duplicate race](#the-documented-duplicate-race)
is not prevented: no object can make one Device's create and another
Device's registration atomic. Stage 2 makes the duplicate harmless instead.

- Commissioning reads the serial number and system UUID from the BMC and
  fails if they differ from the Device's. Admission refuses a BMC key that
  another Device records. A `Prepared` server is the one its record names.
- Enabling, the projector's `Available`, and the allocator each refuse a
  Device with a duplicate, at the moment they act.
- The window left is between the allocator's check and its custody claim.
  Nothing catches a duplicate recorded in it, but that duplicate does not
  change which server the customer gets, because commissioning proved the
  serial number and system UUID over the BMC. The provider host tuple is not
  proven by the BMC; for that alias the recheck is the only protection.

To resolve a conflict, correct the wrong record's identity, or move it to
`Decommissioning`, then `Retired`, and delete it.

### Removing orphaned capacity

The webhook admits the delete of registered capacity when it is `Disabled`;
its annotated Device is missing, another incarnation, or `Retired`; no
MachineAllocation in its namespace that is not `Released` names it; and the
caller may delete it. Capacity that carries a reservation or an adoption also
needs the [reserve permission](#reservation-permission). Enabling needs an `Active` Device of the annotated
incarnation, so the capacity stays `Disabled`. An allocator that selected the
capacity while it was enabled re-reads it after creating its allocation, and
withdraws the allocation, before claiming the Device, if the capacity is gone
or `Disabled`. Any other delete of registered capacity is still denied.

### Disabling races a claim already past its check

Disabling stops every new selection, and every claim that has not yet
re-read the capacity. It does not stop a claim already past that re-read.
The custody claim is a conditional update of the Device's custody alone, and
Kubernetes has no write conditional on a second object, so the claim cannot
also require the capacity to be unchanged. An allocation whose claim passed
the check holds the Device as if it had been made a moment before the
capacity was disabled. It is released the normal way, and while it is not
`Released` the capacity cannot be removed. A test pins this interleaving.

### The Device incarnation

Registered capacity records its Device's incarnation in metadata, never in
its spec: the `registration-device-uid` annotation records the Device UID. Registration keeps it
unchanged. A Device recreated under the same name inherits nothing: the
webhook refuses to enable the old capacity for it, and the projector reports
the capacity not `Prepared` (`DeviceReplaced`), so the allocator never offers
it. The allocator also skips such capacity when it reads the Device after the
offer, and withdraws an allocation that has not claimed its Device once the
Device is no longer the incarnation the allocation names. A Device recreated
after that last check is still not claimed: the custody claim takes the
incarnation from the allocation's `device-uid` label and refuses unless both
the live Device and custody name it, so the allocation is withdrawn and the
allocator selects again (`TestADeviceRecreatedAfterTheLastCheckIsNotClaimed`).
These checks land with stage 2 because enabling is what makes a recreated
Device reachable: before it, registered capacity could not leave `Disabled`,
so it was never offered. The custody claim's check of the live Device
predates stage 2; stage 2 adds the test above, which fails without it.
The capacity is named for its DeviceClaim, not its Device, so its name says
nothing about the incarnation; the annotation alone records it.

### Status writes

`machinecapacities/status` is in the webhook rule. A status write to any
capacity is admitted only from a username in `--capacity-projectors`. The
webhook fails closed, so an outage stops status updates. The allocator
evaluates capacity from live evidence and never reads the conditions, so
stale or edited status cannot make a server allocatable.

### Who may call the webhook

The webhook accepts a client only if its certificate chains to the dedicated
client CA **and** its subject common name is in `--client-identities`. Any
other certificate is refused during the TLS handshake, before a request is
read. The flag is required. The environment must keep the CA dedicated to the
API servers that call the webhook; the identity list is a second check, not a
replacement for that.

### Refusal logs

Each refused request is logged as `admission refused`, with `dryRun` true for
a request that would have changed nothing.

A request refused before a webhook decides it has no admission fields to log:

- A refused TLS handshake is logged as `TLS handshake refused`. Anyone who can
  reach the port can cause one, so each replica logs at most 20 a minute. The
  next line logged counts the dropped ones in `suppressed`. The readiness probe
  opens a connection without a handshake, so it appears here as `EOF`.
- A body that is too large or cannot be decoded is logged as an error with the
  webhook path. Only a client that passed the handshake can cause one.

### Configuration

| Flag | Meaning |
| --- | --- |
| `--client-identities` | Required. Subjects of the API-server webhook client certificates. The base manifest carries a placeholder that admits no caller. |
| `--capacity-projectors` | Required. Usernames of the capacity projector, the only writer of registered capacity status. The service refuses to start when it is empty or still holds the base manifest's placeholder. |

## UI

The Datum dialog uses the existing host-session boundary and isolated read
cache. Without a verified session or registration permission, the Register
server button is disabled and its tooltip gives the reason. The dialog shows
the derived capacity name instead of a name field. A confirmed registration
closes the dialog without a message; the new row in the Servers table is the
confirmation. Missing
host authority, denied registration, unavailable Devices, Devices that are not
Active, partial identity and conflicting identities, including a conflict with
a Retired Device, have explicit explanations. The inventory detail panel shows
a Device's lifecycle; the UI does not edit it. Selecting a Device
snapshots its baseline; neither refetch nor browser blur/focus changes it. A
named current read immediately precedes dispatch. Session changes fence
pending work. After dispatch, an uncertain result keeps the selection, disables
retry in that form, and asks the operator to check whether the derived capacity
exists. A repeat cannot create a second record. The unfenced legacy deletion
helper is never used for rollback.

The registration form sets no pool label. The capacity operator sets it
while the capacity is `Disabled`; see [Enabling registered
capacity](#enabling-registered-capacity). The UI does not yet edit it.

## Verification

Run with Kubernetes 1.37.0 envtest assets:

```sh
KUBEBUILDER_ASSETS="$(go run sigs.k8s.io/controller-runtime/tools/setup-envtest@v0.25.2 use 1.37.0 -p path)" go test -race -count=1 ./...
./hack/validate-overlay-isolation.sh </dev/null
./hack/test-overlay-isolation.sh </dev/null
```

`internal/registration/envtest_test.go` runs the production handler behind the
packaged webhook against a real API server and checks that:

- a duplicate alias across two live Devices is denied for both;
- a missing Device is denied;
- a caller without capacity permission, or without Device read permission, is
  denied;
- an authored name is denied, and concurrent creates for one Device persist
  once;
- a second capacity for the same Device is refused, including against legacy
  capacity;
- without the component, Device `DELETE` succeeds and the backing capacity
  stays `Disabled` and cannot be updated, deleted or re-registered by a
  same-name replacement;
- a Decommissioning or Retired Device cannot be registered, a Retired Device
  still blocks a duplicate, and capacity cannot leave `Disabled` once its
  Device is Decommissioning or Retired;
- a webhook outage blocks capacity registration but not Device writes.

`internal/registration/scope_envtest_test.go` installs the same packaged
webhook and checks that:

- a create or update of capacity not named from its DeviceClaim is denied,
  and a synthetic server-side apply outside `default` is denied;
- a misnamed capacity left from before the rule is removed under the delete
  rules, and blocks registration until it is;
- updates and deletes of registered capacity outside the rules are denied,
  including by the admin;
- removing all or one registration annotation, or changing one, is denied by
  update and by merge patch;
- an unannotated create under its DeviceClaim's name is denied;
- with the backend closed, every capacity write fails closed, the status
  write included, while Device writes succeed.

`internal/registration/planned_envtest_test.go` installs the same packaged
webhooks and checks that:

- planned capacity is created for an existing claim and profile, refused for
  a missing profile, reserved with the CRD's tenant-kind check, and never
  enabled;
- attaching refuses a write that also changes the pool, then attaches, and
  the reservation and pool are unchanged afterwards;
- an attached Device can be neither changed nor cleared;
- attaching refuses a Device that does not match the claim and a slot with a
  second candidate, and admits once staff correct the claim and retire the
  second Device;
- planned capacity blocks no other server's registration;
- a DeviceClaim delete is refused while capacity names it, reserved planned
  capacity is then deleted, the claim is deleted, and a planned create for
  the missing claim is refused;
- of two concurrent attaches of one capacity exactly one persists and the
  other gets a conflict;
- a DeviceClaim for a model not in the catalog, or at a height that differs
  from the model's, is refused, as is an update to a missing model; with the
  service gone, an update that keeps the model is still admitted and a create
  fails closed.

`internal/registration/tenancy_envtest_test.go` installs the same packaged
webhook with a handler whose project client and SubjectAccessReview fail the
test if they are reached, and checks that:

- a cluster-admin caller routed through a project outside the provider scope
  cannot register, and cannot learn why registered capacity stays `Disabled`;
- when `Resolve` returns a different route name than the one requested, a
  registration and an update that would leave `Disabled` are both denied.

`internal/registration/tenancy_test.go` checks the same two cases on the
handler directly. Disabling the scope check, or either route-name check, fails
these tests.

`internal/registration/deletion_envtest_test.go` applies the component from
its manifest and checks that:

- the CRD transition rules accept `Active`/`Decommissioning` moves and
  `Decommissioning` to `Retired`, and reject `Active` to `Retired` and every
  move out of `Retired`;
- deleting an Active or Decommissioning Device is denied for every caller,
  and deleting a Retired Device is allowed;
- with the shipped binding, which has no `paramRef`, the policy evaluates with
  a null `params` and no error, and a would-be cleanup username is denied;
- `deletecollection` over mixed Devices denies those that are not Retired;
- after the namespace is deleted, its Devices can be deleted. envtest has no
  namespace controller, so the test issues the controller's deletions itself
  and they are admitted because `namespaceObject` has a deletion timestamp;
- Devices in other namespaces stay protected;
- with the ConfigMap and a `paramRef` set as a deploying repository sets them,
  a listed username deletes Active and Decommissioning Devices and a mixed
  collection. The admin, an unlisted user, and usernames that are a prefix,
  superset, embedding, suffix or different case of a listed name are denied,
  as is a user who holds a listed name only as a group. The Retired and
  deleting-namespace exceptions still admit unlisted callers;
- a Milo-style purge, the listed user's collection delete in `default` and in
  another namespace with mixed lifecycles, removes every Device;
- a `paramRef` to a missing ConfigMap under `parameterNotFoundAction: Deny`
  denies every delete with `422 Invalid`, including a Retired Device, the
  listed user, a Device in a deleting namespace and the purge.

`internal/registration/deletion_policy_test.go` evaluates the component's
expression offline with the API server's admission CEL compiler, for cases
envtest cannot produce, such as an empty username: it never matches empty
entries, and padded, CRLF-separated entries match only exactly.

Unit tests cover the remaining negative cases, the handler's own scope test
(misnamed create, update and status are refused before any read, and a
misnamed delete is judged by the delete rules; annotation additions, removals
and changes are denied), the planned create, attach, planned update and
DeviceClaim guard cases in `planned_test.go`, the DeviceClaim model check in
`claim_model_test.go`, normalization, cross-project
duplicates, project lifetime and the packaged webhook shape.
`cmd/fleet-registration` tests reject unauthenticated and untrusted webhook
transport. `internal/api/inventory/v1alpha1/lifecycle_test.go` runs the
lifecycle default and transition rules through the CRD schema offline. The
overlay isolation tests fail when a root includes the deletion component and
when the component's policy is renamed, made audit-only, fail-open, scoped,
exempted or given a weaker expression. The weaker expressions include
wildcard, prefix, group-based, null-params-allows-all, empty-username and
always-true cleanup clauses. The tests also fail on a different or missing
`paramKind`, and on a `paramRef` in the component with either
`parameterNotFoundAction`. Frontend tests cover the derived name,
conflict marking including Retired Devices, and refusal of Devices that are not
Active, with mocked transport. None of this is a live Milo deployment or an independent
security review.

The publishing workflow applies the server build tag to
`config/base/registration`. A regression applies the workflow's image
transforms to a temporary config tree and asserts the management-plane bundle
uses the published tag and synthetic staging has no registration workload.
