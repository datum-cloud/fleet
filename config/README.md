# Fleet deployment manifests

The customer-facing service is **Bare Metal**. The Milo bundle registers one
Service and ServiceConfiguration named `metal`, with identity
`metal.datumapis.com` and quota resource type `metal.datumapis.com/machines`.
Both catalog resources remain Draft. No separate service is registered for
`fleet.datumapis.com` or `coordination.fleet.datumapis.com`. Environment-owned
entitlements, ServiceAvailability resources, and publication rules must reference
`metal`. See the [API architecture](../docs/architecture/README.md) for group separation
and breaking alpha rename constraints.

The repository publishes Milo and management-cluster manifest roots. They
target different API servers and must be reconciled independently.

| Root | Destination | Contents |
| --- | --- | --- |
| `config/milo` | Milo root control plane | Fleet CRDs (including the `fleet.datumapis.com` inventory kinds), IAM protected resources and roles, service/quota registration, the Device custody and operation kinds with their roles and creator webhook, and the mandatory capacity-registration webhook. Devices can be deleted. |
| `config/milo-synthetic` | A separate non-production Milo control plane | The same kinds, ProtectedResources and roles, with the Device custody kinds but without the creator webhook and the capacity-registration webhook |
| `config/overlays/management-plane` | Fleet management cluster | Fleet CRDs, manager and inert-registration workloads and RBAC, and admission fences. It holds no private records: the Secret-backed records and their namespace are removed. |
| `config/overlays/synthetic-staging` | Fleet management cluster (non-production only) | Management-plane resources plus an explicit synthetic allocator/provider integration |

`config/milo/activity/policies` holds Fleet's ActivityPolicies, which turn
audited changes to Fleet's records into Activity sentences. It is a separate root
for the same Milo control plane: `config/milo` does not include it, because the
`activity.miloapis.com` API is served by the activity-system aggregated
apiserver, and Fleet's CRDs and webhooks must not wait for it. Apply it after
that API is available. See [Activity policies](../docs/development/activity-policies.md).

`config/components/device-deletion-protection` is a reusable component: a
ValidatingAdmissionPolicy and binding that deny a Device `DELETE` unless the
Device is `Retired` or its namespace is being deleted, with no exemptions.
Production-specific configuration lives in the deploying repository, which
opts in by adding the component to the root it applies to Milo. No root in this
repository includes it, and `hack/validate-overlay-isolation.sh` fails if one
does or if the component's policy is weakened. See
[Device deletion protection](../docs/development/inventory-capacity-registration.md#device-deletion-protection).

`config/components/inventory-name-format` is another reusable component: a
ValidatingAdmissionPolicy and binding that refuse to create an inventory record
whose name is not a random ID, ten lowercase Crockford base32 characters that
start with a letter. It checks creates only, so records with older names stay
updatable and deletable. A deploying repository adds it to its Milo root once
every record has moved to an ID; turned on earlier, it refuses the importer's
creates under the old names. No root in this repository includes it, and
`hack/validate-overlay-isolation.sh` fails if one does. See
[Inventory names](../docs/development/README.md#inventory-names).

The synthetic staging overlay excludes the inert-registration service. Pair it
with `config/milo-synthetic` in a **separate non-production Milo control
plane**, not production `config/milo`. That root preserves the
pre-registration synthetic API contract. There is no request field, actor
exemption, or runtime switch that bypasses production registration admission.

The one `fleet-manager` Deployment serves every Milo project that consumes the
`metal` service; see [project discovery](#project-discovery).

The separate `fleet-registration` Deployment serves inert inventory-backed
capacity admission, the DeviceClaim deletion and hardware model checks, the
operation creator webhook, the Machine power webhook, the Machine protection
webhook, and the Installation status webhook. `config/components/machine-power-admission` admits a change to a
Machine's `status.power` only from the identity named by `fleet-registration`'s
`--machine-power-writer` flag, the manager's Milo identity; unset, every power
change is refused. `config/milo` includes it, and `config/standalone` enforces
the same rule with a ValidatingAdmissionPolicy. See
[Machine power](../docs/development/device-custody.md#machine-power).
`config/components/machine-protection-admission` refuses an update that removes
a Machine's protection finalizer from anyone but that same identity; unset,
every removal is refused, so a deleted Machine is released but does not finish
deleting. `config/milo` includes it, and the management-plane overlay enforces
the same rule with a ValidatingAdmissionPolicy. See
[Machine deletion and protection](../docs/development/device-custody.md#machine-deletion-and-protection).
`config/components/installation-status-admission` admits a write to an
Installation's status only from that same identity; unset, every such write is
refused, the manager's included. It is opt-in, and no root includes it. Without
it, the consumer roles can write the status of their own Installations. Follow
[the order to register it](../docs/development/device-custody.md#the-one-writer-of-installation-status).
The service keeps no state: each capacity create is checked against live
Devices and capacities in the provider projects. Its TLS trust, read/SAR
credentials and webhook serving CA are environment-owned; it has no host RBAC
and mounts no service account token. Read the
[registration rollout contract](../docs/development/inventory-capacity-registration.md#production-packaging-and-rollout)
before applying either root: an unavailable service blocks capacity writes,
DeviceClaim deletes, DeviceClaim creates and model changes, operation creates,
Machine power changes and protection finalizer removals globally, and nothing
else. With the opt-in Installation status webhook it also blocks every
Installation status write, so no new installation starts. Pod
TCP readiness is transport-only; it must not
enable UI registration. This does not enable production allocation or
provisioning.

`config/components/service-catalog-staging` is a Kustomize component with
trial Bare Metal prices: committed servers and server setup, which contracts
charge, as billing ServicePricings for `metal.datumapis.com`. It is not part of
`config/milo`; a deploying repository enables it only where it wants these
prices. A price change is a new `-v2` pricing, since a ServicePricing can't be changed.

`config/components/inventory` registers the operator-written `DeviceClaim` and
`Device` kinds of `fleet.datumapis.com` in Milo: their CRDs, ProtectedResources,
and inventory viewer, editor, manager, importer and discoverer roles. The production `config/milo` and isolated
non-production `config/milo-synthetic` roots include it; records
live in the provider project. `config/inventory` renders the CRDs alone for a
legacy management-cluster install and will be removed. See
[Planning and registering physical devices](../docs/operations/physical-inventory.md).

`config/components/device-operations` registers `DeviceCustody`, the Device
operation kinds, `CleaningPolicy`, `AssetNote`, their ProtectedResources, the
coordinator, requester, viewer, power operator, plan guard, cleaning policy
admin and note viewer, author and admin roles, and the creator, cleaning policy
and note author webhooks. `config/milo` includes all of it, and the
`fleet-registration` server serves the webhooks at
`/validate-operation-creator`, `/validate-cleaning-policy`,
`/mutate-asset-note-author` and `/validate-asset-note-author`.
`config/milo-synthetic` includes the kinds, ProtectedResources and roles without
the webhooks, because it installs no registration webhook.
`config/standalone` includes only the CRDs and enforces the
creator and note author rules with ValidatingAdmissionPolicies. See
[asset notes](../docs/development/asset-notes.md). Including the kinds installs no
coordinator: the production manager has no provider, so nothing creates
custody operations there. See [device custody](../docs/development/device-custody.md#cutover-increment-c).

`config/base/bmc-discovery` runs read-only BMC discovery for one Milo project
in a cluster that can reach the BMC network: one replica, no leader election,
unprivileged. It is in no root here; the deploying repository applies it with
its namespace, image digest, Milo kubeconfig Secret and configuration.
`examples/` holds a synthetic credential Secret and a sidecar container
snippet. See [BMC discovery](../docs/operations/bmc-discovery.md).

`config/components/device-uuid-completer-admission` and
`config/components/device-uuid-completer-role` support the optional UUID
completer. No root includes them. See
[completing automatically](../docs/development/imported-device-uuid.md#complete-automatically).

`config/components/commissioning-plan-admission` registers the guard that
refuses a `DeviceCommissioningPlan` create or delete which would take a
qualified server off sale. It is opt-in, and no root includes it. First bind
the Role `fleet.datumapis.com-commissioning-plan-guard`, which
`config/components/device-operations` ships, to the registration service's
project identity on every provider project. Then register the webhook with the
service's serving CA and the API server's client credentials. Otherwise every
plan create and delete is refused. The standalone
and multi-plane setups do not run `fleet-registration`, so plans there are not
guarded. See
[commissioning plans](../docs/development/inventory-capacity-registration.md#commissioning-plans).

`config/standalone` remains a synthetic, same-cluster test environment. It must
not be referenced by either production root. It includes
`config/components/bmc-session-relay` with synthetic tokens and a certificate
the smoke script makes for each run; see
[Management session](../docs/operations/standalone-smoke.md#management-session).

`config/multiplane` and `config/site` are the Flux source for the local
multi-plane acceptance only: Flux definitions per local cluster, Milo test
workloads, the Karmada release, the coordination API and the site's one
Deployment. The harness stages them into an OCI artifact; see
[Flux-reconciled local environment](../docs/operations/gitops.md). They are not
production roots, and neither production root may reference them.

Two paths under them are roots for a cell cluster of physical servers:

| Root | Destination | Contents |
| --- | --- | --- |
| `config/multiplane/coordination` | Cell cluster (and the hub) | The `fleet-coordination` namespace and the handoff and payload CRDs |
| `config/site/hardware` | Cell cluster | `config/site/identity` (the `fleet-site` namespace, ServiceAccount and RBAC) and the `fleet-site` Deployment in hardware mode. It claims no volume and ships no ConfigMap or Secret |

`config/boot-https` is the root for the cluster that owns the boot address:

| Root | Destination | Contents |
| --- | --- | --- |
| `config/boot-https` | The cluster behind the boot address | The `fleet-boot-https` Deployment of two replicas, with its image stamped by the publish run, its PodDisruptionBudget, and the `config/components/boot-windows` component: the `BootWindow` CRD, the `fleet-boot-windows` Namespace, the endpoint's ServiceAccount, its Role and RoleBinding in that namespace, and the window writer policy. It ships no Service, NetworkPolicy, ConfigMap or Secret, and not the endpoint's own namespace |

The environment supplies the endpoint's namespace, boot address, serving
certificate, evidence tokens and everything that exposes it. See
[deploying the endpoint](../docs/operations/https-install.md#deploying-the-endpoint);
`hack/validate-boot-https-render.sh` checks the render.

The Deployment passes the endpoint no argument. Every setting an
environment may change is a variable on the `fleet-boot-https` container,
stated at its default, and the endpoint reads each as the default of one
flag. An environment changes one with a strategic-merge patch that names
the variable:

| Variable | Default in the bundle | Sets |
| --- | --- | --- |
| `FLEET_BOOT_ADDRESS` | Key `boot-address` of ConfigMap `fleet-boot-https` | The IPv4 address firmware is armed with |
| `FLEET_BOOT_MAX_WINDOWS` | `4` | Installs and burn-ins open at once, 1 to 64 |
| `FLEET_BOOT_INSTALLER_DIR` | `/boot/installer` | Where the image holds the installer |
| `FLEET_BOOT_BURNIN_DIR` | `/boot/burnin` | Where the image holds the burn-in image |
| `FLEET_BOOT_PREVIOUS_DIR` | `/boot/previous` | Where the image holds the boot files of earlier builds, which the endpoint serves to windows opened under them |
| `FLEET_BOOT_LOADER_DIGEST` | empty | Optional assertion of the loader's digest, `sha256:<hex>` |
| `FLEET_BOOT_INSTALLER_DIGEST` | empty | Optional assertion of the installer's digest |
| `FLEET_BOOT_BURNIN_DIGEST` | empty | Optional assertion of the burn-in image's digest |
| `FLEET_BOOT_WINDOWS_NAMESPACE` | `fleet-boot-windows` | The namespace that holds the windows and their Secrets. Change it together with the Namespace, the Role and the RoleBinding |
| `FLEET_BOOT_IMAGE_BUCKETS` | empty | Comma-separated Cloud Storage buckets the endpoint reads private OS images from. Empty refuses every window whose image is `gs://`. See [private OS images](../docs/operations/https-install.md#private-os-images) |
| `FLEET_BOOT_FRESH_READS_PER_SECOND`, `FLEET_BOOT_FRESH_READS_BURST` | `10`, `20` | The budget of API reads for requests on the boot port that present a window's boot secret or capability, or name a MAC from the address the window is pinned to |
| `FLEET_BOOT_PROBE_READS_PER_SECOND`, `FLEET_BOOT_PROBE_READS_BURST` | `2`, `4` | The smaller budget of API reads for every other request on the boot port |
| `FLEET_BOOT_WORKER_READS_PER_SECOND`, `FLEET_BOOT_WORKER_READS_BURST` | `10`, `20` | The budget of API reads for requests that carry an evidence bearer token |
| `FLEET_BOOT_API_TIMEOUT` | `3s` | How long one request to the cluster's API may take before the endpoint answers 503 |
| `FLEET_BOOT_LOAD_TIMEOUT` | `2m0s` | The longest one try at loading every window may take, 10 seconds to 30 minutes. The first try gets 10 seconds, and each that runs out of time doubles the next one's up to this |
| `FLEET_BOOT_SHUTDOWN_DELAY` | `1m15s` | How long a stopping replica, already unready, keeps accepting and serving. At least the time the load balancer takes to stop sending to it |
| `FLEET_BOOT_SHUTDOWN_TIMEOUT` | `2m0s` | How long the requests in flight then get. `terminationGracePeriodSeconds`, 210 in the bundle, must be the two together plus at least 15 seconds |

An empty value is the same as an unset variable. A malformed value stops the
endpoint at start with the variable's name in the error. The endpoint
derives all three digests from the files it serves, so no environment needs
an assertion: one that names another digest stops the endpoint at start.

The endpoint keeps its windows as objects in the API of the cluster it runs
in, so a rollout does not interrupt an install or a burn-in. The Deployment
runs two replicas and replaces them one at a time, each ready only once it
has loaded the windows, and a PodDisruptionBudget keeps one serving through
a node drain. A stopping replica waits for no window: it turns unready,
serves for 75 more seconds while the load balancer stops sending to it, and
gives the requests in flight 2 minutes. A replica that is unsure of an
answer gives 503, which every caller retries. Each image carries the boot
files of the builds before it, so a rollout that changes the loader, the
installer or the burn-in image serves the windows opened before it; the
few cases that can still fail an operation are listed under
[what can still fail an install](../docs/operations/https-install.md#what-can-still-fail-an-install).
A startup probe gives a replica five minutes to read its boot files from a
cold disk before the liveness probe counts. See
[redeploying the endpoint](../docs/operations/https-install.md#redeploying-the-endpoint)
and [what the environment changes with this version](../docs/operations/https-install.md#what-the-environment-changes-with-this-version).

`config/components/boot-windows` is the Kustomize component the root
includes. It holds the `BootWindow` CRD, the `fleet-boot-windows` Namespace,
the `fleet-boot-https` ServiceAccount,
a Role and RoleBinding in the `fleet-boot-windows` namespace, and two
admission policies. One lets only that ServiceAccount's username create a
window or update its status, and lets nobody update a window in any other
way. The Role reaches the windows and the Secrets of that namespace, and no
Secret in the endpoint's own namespace. The Role grants its verbs on every
Secret in the window namespace, because RBAC cannot limit a create or a
list by name. So the other policy keeps every other Secret out of that
namespace: there, only the endpoint creates or updates a Secret, and only
as the Secret of a window. It selects the namespace by the label
`boot.fleet.datumapis.com/window-store` on the component's Namespace. The
environment creates the endpoint's namespace, and whoever applies the root
needs the right to create a CRD, a Namespace and an admission policy. Both
policies name the ServiceAccount `fleet-boot-https` in the namespace
`fleet-boot-https`: an environment that runs the endpoint under another
name or namespace must patch both policies and the RoleBinding with it. See
[boot windows in the API](../docs/operations/https-install.md#boot-windows-in-the-api).

Every published bundle names a boot image its own publish run built, and
its site image carries that image's digests. That image also holds the boot
files of earlier builds, taken from the image published before it only
after the publish run verified that image's build record; see
[the build record of a previous image](../docs/operations/https-boot-diagnostic.md#the-build-record-of-a-previous-image).
The boot image trusts one boot
CA and calls one boot address, chosen by what published the bundle: a push
to `main` or a release tag. Apply `config/boot-https` only in the
environment that publish line was built for; see
[the image](../docs/operations/https-boot-diagnostic.md#image).

The environment supplies the site's delivery declaration and BMC
credentials, and the cell name. See
[hardware cell deployment](../docs/operations/site-execution.md#hardware-cell-deployment);
`hack/validate-hardware-site-render.sh` checks the render.

`config/overlays/synthetic-staging` is the temporary Milo-routed acceptance
environment. It uses the real Device custody, exclusivity, release, and reuse
implementation, but substitutes synthetic admission and provider evidence. It
accepts only networkless claims whose power is unset or `Off`, and places each
on capacity in the Machine's own Location;
its status conditions identify that boundary. The manager engages every
consuming project and serves each one, except the provider project, with the
synthetic handler under that project's own identity. What a project may see and
acquire comes from the provider project's MachineOfferingAssignments, not from
configuration: the publisher writes one MachineClass per granted offering and a
protected copy of each granted profile into every engaged consumer, and a new
allocation is admitted only while an Active assignment grants the project that
offering and profile. Each allocation records both project lifetimes and the
accepted offering. Provider events wake the Machines of every engaged consumer
directly; no polling resync is enabled.

The simulator is a site. It runs in a separate `fleet-synthetic-provider`
Deployment behind a ClusterIP Service. The manager runs the custody coordinator
loop, and reaches the site through Service DNS with the site API bearer token.
The environment must supply the `fleet-system/fleet-synthetic-provider-auth`
Secret with a `token` key; the environment generates it, for example through
External Secrets with `CreatedOnce`. The provider has its own service account with token
automount disabled and no RBAC grants. Its NetworkPolicy permits runtime ingress
only from manager pods in the same namespace and denies egress. The runtime uses
cluster-local HTTP; this is a synthetic staging boundary, not a production
transport-security design. The admin listener is disabled.

The site keeps its store in memory and claims no volume. The store holds each
Device's fence and its simulated server. A provider pod that restarts forgets
them and any run in progress.
It runs one replica with a `Recreate` strategy, because two provider pods would
hold two stores. Do not scale it above one. Manager rollouts do not restart the
provider. The site reads its token from the projected Secret
directory, allowing rotation without a restart; projection skew may temporarily
reject requests. This overlay must never be promoted to production.

### Moving from the Secret-backed staging

The cutover to Device custody deletes the private records, their namespace and
RBAC, and the manager's `--private-namespace` flag. It adds no migration and
reads no old record. An environment that ran the old overlay must do the
following before the new manager runs:

1. Release every old synthetic allocation, or discard the synthetic state. Do not
   treat missing public Machines as proof of cleanup.
2. Make sure the provider project has its records: Devices with their BMC
   endpoints and identities, and the capacities, as in [Planning and
   registering physical devices](../docs/operations/physical-inventory.md).
   Records GitOps already manages stay with it; import by hand only the ones it
   does not.
3. Create three Milo identities that sign in with client certificates, bind
   one to `fleet.datumapis.com-device-coordinator`, one to
   `fleet.datumapis.com-device-wipe-requester` and one to
   `fleet.datumapis.com-capacity-projector` in the provider project, and
   issue each a client certificate with a cert-manager Certificate whose
   Secret is the one below. Bind each role on the provider project, not on
   one namespace: evaluating capacity lists Devices in every namespace to
   find a duplicate identity. Where the manager runs with
   `--bootstrap-payloads`, also bind the coordinator's identity to
   `fleet.datumapis.com-device-bootstrap-reader`.
4. Give the manager's own identity, the Metal provider, these roles in the
   provider project: `metal.datumapis.com-controller`, which now deletes an
   allocation that lost its Device before it held it;
   `fleet.datumapis.com-device-installation-requester`; and
   `fleet.datumapis.com-inventory-discoverer`, because in synthetic staging the manager writes the
   fixture discovery of the site's Devices. One manager process holds all
   three component credentials. Each write carries its own component's
   identity, but the process can act as any of them: this is the synthetic
   seam, not production separation.
5. Replace the site enrollment placeholder with the Devices the site serves.
6. Delete the old `fleet-system-private` namespace and its Secrets by hand.
   Its manifest was never pruned, so Flux leaves it in place.
7. After rollout, verify both Deployments and Service routing. An earlier
   bundle created the `fleet-synthetic-provider-state` claim with pruning
   disabled; nothing mounts it now, so delete it by hand. Do not test an
   allocation yet: no capacity is allocatable until its Device is commissioned.

#### Commissioning the synthetic Devices

All environments select plans without an independent approval. Creating a plan
alone requests no work. An authorized operator submits a separate commissioning
request that pins the stored plan incarnation, generation, digest and content.
The legacy `approval` field is an incarnation pin, not a credential. Deleting
an approval no longer revokes a plan: delete or supersede the plan instead.

Before upgrading an existing provider:

1. Disable allocation on affected capacities and stop new commissioning submissions.
   Keep the old coordinator and routes running until admitted work drains. Separately resolve pending requests before
   restarting: the new coordinator may admit an old request without a new submission.
2. Review all matching plans, including formerly unapproved plans. A still-current
   passing result can make capacity allocatable again without a new run if a deleted
   approval was the only thing withholding it. A newly eligible competing plan can
   instead make selection ambiguous and withdraw capacity.
3. After upgrading, keep allocation disabled until the provider verifies each Device's
   selected plan, evidence and preparation and health conditions. Re-enable only
   capacities intended for allocation and verify their resulting availability.

On a fresh installation without commissioning evidence, capacity is not prepared.
Commission each synthetic Device before testing allocation. Substitute your own
Devices, namespace and people in the examples below.

1. **Bind the plan-author and commissioning-operator roles** on the provider project. The same person may hold both.

   ```yaml
   apiVersion: iam.miloapis.com/v1alpha1
   kind: PolicyBinding
   metadata:
     name: fleet-plan-author-example
     namespace: example-provider-project
   spec:
     roleRef:
       name: fleet.datumapis.com-device-commissioning-plan-author
       namespace: milo-system # where the environment installs the Fleet roles
     subjects:
       - kind: User
         name: plan-author@example.com
         uid: 00000000-0000-4000-8000-0000000000a1
     resourceSelector:
       resourceRef:
         apiGroup: resourcemanager.miloapis.com
         kind: Project
         name: example-provider-project
         uid: 00000000-0000-4000-8000-0000000000f1
   ```

   Create the corresponding binding for
   `operator@example.com` with
   `fleet.datumapis.com-device-commissioning-operator`.

2. **Author the plan.** An inventory editor labels the Devices the plan
   covers, and the plan author creates the plan. `creator` must be the author's own username, and
   `uid` only if their credential carries one. The content describes the
   hardware every covered Device must have.

   ```sh
   kubectl label device server-example-001 -n default fleet.datumapis.com/hardware-model=synthetic
   ```

   ```yaml
   apiVersion: fleet.datumapis.com/v1alpha1
   kind: DeviceCommissioningPlan
   metadata:
     name: synthetic-plan-v1
     namespace: default
   spec:
     creator:
       username: plan-author@example.com
     deviceSelector:
       matchLabels:
         fleet.datumapis.com/hardware-model: synthetic
     content:
       inspection:
         cpu: {architecture: amd64, cores: 2}
         memory: {capacity: 2Gi}
         disks: {count: 1, minCapacity: 2Gi}
         interfaces: {count: 1}
       firmware:
         - {component: BMC, version: 1.0.0}
       burnIn:
         image:
           name: synthetic-burn-in
           digest: sha256:0000000000000000000000000000000000000000000000000000000000000000
         duration: 1m
   ```

4. **Add hardware and firmware to the site enrollment.** The synthetic site
   inspects what its enrollment says each Device has. Give every Device in
   the `fleet-synthetic-site-enrollment` ConfigMap a `hardware` field and a
   `firmware` list that meet the plan; a Device without `hardware` cannot be
   commissioned. The manager and the synthetic provider read the ConfigMap
   only when they start, so this is best done with step 5 above, before the
   new manager runs. A change made later takes effect after a rollout of
   both; the provider's `Recreate` strategy keeps its store safe:

   ```sh
   kubectl rollout restart deployment/fleet-synthetic-provider deployment/fleet-manager -n fleet-system
   ```

   ```json
   {"default/server-example-001": {
     "bmcEndpoint": "https://192.0.2.31:443",
     "systemUUID": "00000000-0000-4000-8000-000000000031",
     "bootMACAddress": "02:00:00:00:00:31",
     "bmcPublicKeySHA256": "3131313131313131313131313131313131313131313131313131313131313131",
     "disks": ["disk-0"],
     "hardware": {
       "cpu": {"architecture": "amd64", "cores": 2},
       "memory": "2Gi",
       "disks": [{"name": "disk-0", "capacity": "2Gi"}],
       "interfaces": [{"name": "primary", "macAddress": "02:00:00:00:00:31"}]
     },
     "firmware": [{"component": "BMC", "version": "1.0.0"}]
   }}
   ```

5. **Create one commissioning per Device.** The operator creates each one
   under the plan, with an exact copy of its content and the Device's
   incarnation label, again computed from the stored objects. Create, do not
   apply: the name is generated.

   ```sh
   kubectl get devicecommissioningplan synthetic-plan-v1 -n default -o json > plan.json
   kubectl get device server-example-001 -n default -o json > device.json
   go run ./hack/commissioning-request commission --plan plan.json --device device.json \
     --username operator@example.com --reason "synthetic intake" | kubectl create -f -
   ```

6. **Wait for `Prepared` and `Available`.** Each commissioning should end
   `Succeeded` with result `Passed`, and the capacity projector then sets
   `Prepared`, `Healthy` and `Available` to `True`:

   ```sh
   kubectl get devicecommissionings -n default
   kubectl wait machinecapacity --all -n default --for=condition=Available --timeout=10m
   ```

   A `Failed` result names what did not match the plan in its evidence. Fix
   the enrollment or the plan (a changed plan is a new plan, approved again)
   and commission again.

7. **Then verify a fresh allocation** and its verified release.


Render the Milo and management-cluster roots before publishing the Kustomize bundle:

```sh
kustomize build config/milo >/dev/null
kustomize build config/milo-synthetic >/dev/null
kustomize build config/overlays/management-plane >/dev/null
kustomize build config/overlays/synthetic-staging >/dev/null
```

## Unverified handoff

The manager's `--physical-unverified-handoff` flag binds a physical server
that nobody has held yet to a customer with no verified wipe before it, and
admits that server's installations. Only a release wipes a server, so a new one
has no wipe to show. The flag must never reach production.

The flag never hands on a used server. A server counts as used when:

- another allocation names it or pinned one of its drives by serial number, in
  any phase,
- an installation or a wipe was made on it for another allocation, or
- its custody, or that of a server with the same system UUID, serial number or
  drive, is marked as held by another allocation before.

The mark outlives the other records and the Device, so a server whose records
were deleted, or that was registered again under another name, is still refused.
See [a used server is remembered](../docs/development/device-custody.md#a-used-server-is-remembered).
A Device with no system UUID or serial number, or whose drives discovery has not
read, is not bound either.

Such a server needs a verified wipe with the flag on or off. The allocator
checks this when it picks a server, custody checks it again in the same write
that claims it, and once more before it admits or sends each installation. A
server freed by hand without a wipe is therefore refused, and so is one that
was bound allocation-only before. While the records cannot be read, nothing is
bound.

This covers servers that Fleet installs. An allocation-only customer reaches the
server outside Fleet, and Fleet neither wipes that server nor looks for an
earlier holder before the bind, so such a customer can read what an earlier
holder left. The provider must clean a server before it reserves it that way.

What stays the same when a manager with this rule replaces an earlier one that
ran with the flag:

- The flag is still accepted, so no manager fails to start.
- An allocation that already holds its server keeps it, and its Machine runs on.
- An installation that was already sent to the site runs to its end.
- A new installation for an existing allocation is refused only when the
  records show that its server had an earlier holder. It waits while the Device
  does not show which server it is.

`hack/validate-unverified-handoff.sh` renders every Kustomize root under
`config` and fails if a root turns the flag on, unless the root is on the
list of lab roots in `hack/unverified-handoff-validator.go`. The production
roots are `config/milo` and `config/overlays/management-plane`; neither may be
listed. The list holds one root:

| Lab root | Why it may turn the flag on |
| --- | --- |
| `config/overlays/physical-catalog-staging` | The non-production overlay that serves physical servers which have never been wiped. It builds on `config/overlays/synthetic-staging`, which must never be promoted to production. |

A root outside that list also fails if the cluster could supply the flag
where the rendered output does not show it. The check reads the command and
arguments of each container that runs the manager, or could run it, and
refuses:

- `$(NAME)`, when `NAME` is not a literal `value` or a `fieldRef` in the same
  container. A Secret, a ConfigMap, `envFrom`, a label and an annotation are
  all refused, and so is a name the container does not set.
- `${NAME}`, a substitution that is still unresolved, anywhere in an argument
  or in a variable the argument uses.
- A literal variable that completes the flag's name.
- A `command` or `args` that is not a list of strings.

`$(NAME)` from any source is accepted as a flag's value in the one form
`--flag=$(NAME)`, with the flag's name written out. Kubernetes never splits an
argument, so the value cannot become another flag. The two-argument form,
`--flag` and then `$(NAME)`, is refused unless `NAME` is a literal `value` or
an accepted `fieldRef`. The error names the container and the variable.

A new root is refused until it is added to that list with its reason. A file
that names the flag outside a lab root also fails, because a deploying
repository could include it in a production root. A listed root that no longer
turns the flag on must be removed from the list. `hack/test-unverified-handoff.sh`
proves each of these refusals.

The check covers the roots in this repository. A deploying repository that
adds the flag in its own overlay is outside it, so that repository must run
the same check on what it renders for production.

The flag only changes an allocation that records no wipe. When an allocation
does name a wipe, custody reads that wipe before it admits or dispatches an
installation, with the flag on or off; see
[allocation HTTPS installations](../docs/operations/site-execution.md#routing-a-providers-physical-devices).

## Published artifacts

`.github/workflows/publish.yml` publishes the multi-architecture manager image
as `ghcr.io/datum-cloud/fleet` and then publishes `config` as
`ghcr.io/datum-cloud/fleet-kustomize`. The bundle publisher stamps the exact
manager image tag into `config/base/manager`, so an environment consumes one
matched image and manifest revision.

Images and the bundle are published only from a push to `main` and from a
release tag (`v*`). A pull request builds every image without pushing it, in
`.github/workflows/image-build.yml`, and no other branch publishes anything.
Every image and the bundle carry the same tags:

| Published from | Tags, in order |
| --- | --- |
| `main` | `v0.0.0-main-<commit time>`, `v0.0.0-main`, `v0.0.0-<short commit>` |
| Release tag `v1.2.3` | `v1.2.3`, `v1.2`, `v1`, `latest`, `v0.0.0-<short commit>` |

`<commit time>` is the commit's time in UTC as `YYYYMMDD-HHmmss`, and
`<short commit>` is the first seven characters of the commit. The first tag in
each row is the one stamped into the bundle. `v0.0.0-main` and `latest` move
with each publish; the others name one commit. A deployment that follows the
development line selects bundle tags that start with `v0.0.0-main-` and takes
the newest. A deployment that followed a working branch's tags must be
repointed to that prefix, because no working branch publishes any more.

A publish run publishes every image and then the bundle, or it publishes no
bundle: each job runs only when the jobs it needs succeeded. A release tag
needs its own boot root and boot address before it publishes the boot image,
the site image or the bundle. The other images do not wait for that check,
and a run that fails it leaves them pushed with no bundle that names them; see
[the image](../docs/operations/https-boot-diagnostic.md#image).

`hack/validate-workflows.sh` fails when a workflow's trigger names a branch
other than `main` or a tag other than `v*`, when a workflow that publishes
can run on anything but a push or a manual run, when the shared
`datum-cloud/actions` workflows are used at more than one version, or when
any other action is not pinned by a full commit hash. CI runs it, through
its self-test:

```sh
./hack/validate-workflows.sh
./hack/test-validate-workflows.sh
./hack/boot-https/test-publish-inputs.sh
```

A merge requires one check, `ci / Build and test`. It is the last job in
`.github/workflows/ci.yml`, and it passes only when every other job there
passes. `hack/validate-workflows.sh` also fails when a job in that file is
missing from its `needs`. To add a check that a merge must pass, add a job to
that file, or have it call a workflow of its own.

The same workflow publishes the portal plugins as
`ghcr.io/datum-cloud/fleet-consumer-ui-plugin` (cloud-portal) and
`ghcr.io/datum-cloud/fleet-provider-ui-plugin` (staff-portal), and stamps their
tags into `config/components/consumer-ui-plugin` and
`config/components/provider-ui-plugin`. The management-plane overlay includes
both components. Each serves its plugin over HTTPS inside the cluster only; the
portals' servers fetch it from the URLs in the `metal` ServiceConfiguration's
`userInterface`.

The images can be built locally with:

```sh
docker build -f build/manager.Dockerfile .
docker build -f build/ui-plugin.Dockerfile --build-arg PLUGIN=consumer .
docker build -f build/ui-plugin.Dockerfile --build-arg PLUGIN=provider .
```

Publishing an image does not relax the readiness boundary below. Deployment
owners must select an immutable workflow-produced tag or digest and must not
promote the Fleet Service while the production integration remains fail-closed.

## Environment-owned inputs

The management-plane root intentionally does not contain a
`fleet-manager-config` ConfigMap. The environment overlay must create that
ConfigMap in `fleet-system` with a `config.yaml` key. The mount paths below
match the Deployment:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: fleet-manager-config
  namespace: fleet-system
data:
  config.yaml: |
    apiVersion: config.fleet.datumapis.com/v1alpha1
    kind: FleetManager
    authorityID: <configured Milo authority ID>
    discovery:
      mode: milo
      discoveryKubeconfigPath: /var/run/fleet/milo/kubeconfig
      projectKubeconfigPath: /var/run/fleet/projects/kubeconfig
      consumerScopedProjection:
        providerProject: <metal Service producer project>
        serviceNames:
          - metal.datumapis.com
```

The former `authorityID` and `projectName` keys are gone: projects are
discovered, not configured. `providerProject` is the project that hosts the
`metal` ServiceConsumers: the Service's `producerProjectRef`. `serviceNames` must be exactly `[metal.datumapis.com]`. The
manager rejects other names, unknown fields, and milo mode without
`consumerScopedProjection`. `discovery.mode: single` with `discovery.project:
<name>` serves one named project instead, for standalone use and tests.

The non-production `synthetic-staging` overlay additionally requires this key
in the same ConfigMap:

```yaml
data:
  providerProjectName: <provider Milo Project name>
```

What each consumer project sees and may acquire comes from the provider
project's `MachineOffering` and `MachineOfferingAssignment` objects; see
[Offerings and access](#offerings-and-access).

The overlay also takes these inputs for the custody coordinator, which the
manager runs under its leader lease together with fixture discovery:

| Input | Flag | Content |
| --- | --- | --- |
| Secret `fleet-system/fleet-custody-coordinator-client-cert`, keys `tls.crt` and `tls.key` | `--synthetic-coordinator-client-cert-dir` | The Milo client certificate of an identity with the `fleet.datumapis.com-device-coordinator` role in the provider project, and with `fleet.datumapis.com-device-bootstrap-reader` where the manager runs with `--bootstrap-payloads`, as a cert-manager Certificate writes it. Supplied by the environment. |
| Secret `fleet-system/fleet-release-controller-client-cert`, keys `tls.crt` and `tls.key` | `--synthetic-release-client-cert-dir` | The Milo client certificate of an identity with the `fleet.datumapis.com-device-wipe-requester` role in the provider project. The release controller uses it to create release wipes and to consume recoveries and wipe requests. Supplied by the environment. |
| Secret `fleet-system/fleet-capacity-projector-client-cert`, keys `tls.crt` and `tls.key` | `--synthetic-projector-client-cert-dir` | The Milo client certificate of an identity with the `fleet.datumapis.com-capacity-projector` role in the provider project. The same identity writes each server's `ServerStatus` summary ([server status](../docs/development/server-status.md)). Supplied by the environment. |
| ConfigMap `fleet-system/fleet-synthetic-site-enrollment`, key `enrollment.json` | `--synthetic-site-enrollment-file` | The Devices the synthetic site serves, keyed `<namespace>/<name>`, each with its BMC endpoint, system UUID, boot MAC address, key digest and disks. The overlay ships a synthetic placeholder for `server-example-001`, and an environment replaces it with the Devices it imports. |
| `--synthetic-device-namespace` | Default `default` | The namespace of the Devices, capacities and allocations in the provider project. Every enrolled Device must be in it. |

The manager's own identity is the Metal provider. Fixture discovery is written by
the manager because the synthetic site has no API credential. The cutover
requires a person to re-import the records and create the two credentials; see
[Moving from the Secret-backed staging](#moving-from-the-secret-backed-staging).

The publisher never adopts, overwrites or deletes an object it does not own,
refuses mutable profile-copy drift, and refuses replacement source or project
lifetimes. It writes only into engaged consumer projects, never the provider
project, and only consumer classes containing `spec.source`, exact profile
copies, and the permitted summary in `resolvedClass` status. These checks
exercise the publication and shared-allocation shapes, but the resulting
conditions remain explicitly synthetic authority rather than production
IAM/catalog evidence.

### Offerings and access

The provider project defines what it sells in the
`provider.metal.datumapis.com/v1alpha1` API group. Consumers hold no
permission on it.

- `MachineOffering` is the provider-side definition of a class: its profile
  policy (allowed profiles, and whether consumers may bring custom profiles),
  its management access, and the capacity selector Fleet allocates from. The
  selector is never published. `capacity.reservedOnly: true` sells only
  servers reserved for the requesting project, and grants the offering to
  every project holding a reservation in its pool without an assignment; the
  status lists those projects and whether each catalog holds the class.
- `MachineOfferingAssignment` grants one offering to an audience: every engaged
  consumer (`audience.entitledProjects.enabled: true`) or one named project
  (`audience.projectRef.name`). `profiles.mode: AllSupported` (the default)
  follows the offering, custom profiles included when the offering permits
  them; `Selected` grants only the listed profiles and never custom ones.
  `state: Suspended` stops new acquisitions; allocations already made keep
  working and release normally. Grants are additive. The status reports
  `Accepted`, `Revoked` and `Published`, with how many engaged projects are
  eligible and how many hold the published catalog.

Bind the provider's people to `metal.datumapis.com-provider` (full access) or
`metal.datumapis.com-provider-viewer` (read only) in the provider project. The
manager's identity needs `metal.datumapis.com-controller` in the provider
project too: the publisher reads offerings, assignments, profiles, capacity
reservations and MachineAllocations there and writes assignment and offering
status, and it writes MachineClasses in consumer projects.

No project identity is configuration. When a project engages, the manager reads
its Project through the root Milo credential, rejects missing, deleting, or
UID-less projects, and binds that UID to the project's runtime. It verifies the
identity again before every reconcile, so a project deleted and recreated under
the same name is never served under the old lifetime. A missing ConfigMap
prevents the Pod from starting; an invalid configuration, or an unresolvable
synthetic consumer or provider project, makes the binary exit. The environment
overlay must also replace `ghcr.io/datum-cloud/fleet:latest` with an immutable
digest or release tag.

The environment must provide two Secrets in `fleet-system`:

- `milo-configuration-kubeconfig`, key `value`: the root Milo kubeconfig (the
  existing Secret, now the discovery credential). It lists Services and gets
  Projects.
- `fleet-manager-project-kubeconfig`, key `value`: the Milo kubeconfig
  template, in the same shape as the discovery Secret. Its host is re-addressed to
  `/apis/resourcemanager.miloapis.com/v1alpha1/projects/<project>/control-plane`
  for the provider project (ServiceConsumer watch) and each engaged project.
  It may hold the same credential as the discovery Secret.

It may provide a third, which the Deployment mounts as optional:

- `fleet-bootstrap-digest-key`, key `key`: the custody coordinator's 32-byte
  bootstrap digest key, as 64 hexadecimal characters (`openssl rand -hex
  32`), read by `--bootstrap-digest-key-file`. One key per environment, from
  its secret manager. Without it the manager starts, and only installations
  that name a bootstrap Secret are refused. Replacing it takes a restart and
  changes every digest, so pinned installations are refused until they pin
  a digest recorded under the new key. See
  [Resolving a bootstrap Secret](../docs/development/device-custody.md#resolving-a-bootstrap-secret).

The manager never uses the root endpoint as a project cache. Kubeconfigs,
service-account tokens, provider credentials, and rendered Secrets remain owned
by the deploying repository and must not be added to this repository.

### Role bindings

Bind the manager's Milo identity to:

- `metal.datumapis.com-controller` so that it applies in every project that
  consumes `metal`. Bind it at the scope Compute's consumer-scoped controller
  identity uses for consumer projects, not per project: projects join and leave
  dynamically. The role holds `core.miloapis.com/events.create` and
  `events.get`, so the manager can record a Machine's results in its
  customer's project for History. Without them, results are still written,
  each up to 2 minutes late.
- `metal.datumapis.com-controller-discovery` (`services.list` at the root;
  `serviceconsumers.list` and `.watch` in the provider project;
  `projects.get` for every consuming project's identity).

If the two kubeconfigs use different identities, the discovery identity needs
the discovery role and the project identity needs the controller role plus
`serviceconsumers.list` and `.watch`.

Fleet, NSO, quota, entitlement, Namespace, and Event access goes through the
routed Milo project credential. The management-cluster service account has no
cluster-wide role. It receives only leader-election access in `fleet-system`:
its lease, and the Events leader election records there.
It holds no Secret access: allocations, custody and operations live in the
provider project, not in the management cluster. `fleet-system` has Flux pruning
disabled.

### The bootstrap reader role reads every Secret in the provider project

`fleet.datumapis.com-device-bootstrap-reader` holds
`core.miloapis.com/secrets.get` and nothing else. Bind it to the coordinator's
identity on the provider project, beside
`fleet.datumapis.com-device-coordinator`, only where the manager runs with
`--bootstrap-payloads`. Without the flag the coordinator refuses an installation
that names a Secret with `BootstrapUnsupported` and does not read the Secret, so
it needs no permission on Secrets.

Where the role is bound, its reach is an accepted exposure. The coordinator
needs one Secret at a time, the one a staff `DeviceInstallation` names in
`spec.bootstrapSecretRef`, but Milo cannot limit the permission to it:

- A Role lists permissions and has no field for a name, a namespace, a label or
  a Secret type.
- A PolicyBinding covers one named object or every object of a kind. The
  Secrets that installations will name do not exist when the role is bound.
- Milo's authorizer does not look at the namespace of a request in a project,
  so a namespace kept for these Secrets would not narrow the permission.

The role grants `get` only, with no list, watch or write. The coordinator
refuses a Secret that is not of type `fleet.datumapis.com/cloud-init`. That
check limits what it installs, not what it can read. No other Fleet role holds
a permission on Secrets.

If the API server forbids the read, the installation waits as `Pending` with
`BootstrapUnavailable`, and its message names the role to bind. It goes on once
the role is bound. If that takes longer than five minutes from the create, it is
cancelled as `Expired`, and that message repeats the cause. Nothing is sent to
the server. After you bind the role, create a new installation.

Where the role is bound, treat the coordinator's credential as able to read
everything in the project:

- Before you bind the role, list the project's Secrets and move out any the
  coordinator must not read.
- Keep BMC credentials out of the provider project. BMC discovery and the sites
  read them from [namespaces in their own
  clusters](../docs/operations/bmc-discovery.md#credential-namespace), with
  other identities.

Earlier releases granted the permission in
`fleet.datumapis.com-device-coordinator`. To upgrade an environment that runs
with `--bootstrap-payloads`, do these in order:

1. Apply a release that has both the bootstrap reader role and the permission
   in the coordinator role.
2. Bind the bootstrap reader role to the coordinator's identity.
3. Check that the PolicyBinding reports `Ready`. An install from a Secret proves
   nothing yet, because the coordinator role still grants the read.
4. Apply this release's roles, then install once from a bootstrap Secret.

If the roles are applied before the binding, only installations that name a
Secret are affected: they wait and then expire, as above. Nothing else needs the
permission. Bind the role to recover.

An environment without the flag binds nothing. To turn the flag on later, bind
the role first. To turn it off, restart the manager without the flag, then
remove the binding.

The person who names a Secret is checked when the installation is created, and
not again when the coordinator reads the Secret; see [Naming a bootstrap
Secret](../docs/development/device-custody.md#naming-a-bootstrap-secret).

## Project discovery

`fleet-manager` serves every project that has an Active, not-deleting
ServiceConsumer for the `metal` service (`metal.datumapis.com`), through the
service catalog's multicluster-runtime consumer provider. Each engaged project
gets its own runtime: the identity read from Milo, a client and cache bound to
that project's control plane, a verifier run before every reconcile, its own
mappers, and its own lifecycle owners. Every request carries its project's
cluster name and is reconciled only through that runtime, and only when the
runtime's identity matches the request. A MachineAllocation lives in the
provider project and is named from the consumer project's UID and the Machine
UID, so equal Machine UIDs in two projects never share one.

The synthetic provider project may itself be an Active `metal` consumer. It
then engages like any other consumer, but with blocked lifecycle handlers and
the requested-hardware projector only: it is never served by the synthetic
handler, never published into, and never woken by provider events.

The consumer provider watches every ServiceConsumer in the producer project,
for every service that project produces, and filters by service only inside
its reconcile. The manager drops ServiceConsumer events for other Services
before they are queued, so they cause no reconciles, and a failing engagement
is retried with per-key exponential backoff by `metal` consumers only.

The manager holds one host-cluster lease (`fleet-manager.fleet.datumapis.com`);
only the holder reconciles. Project engagement runs on every replica, so a
standby is warm.

### Departure

When a project leaves the consumer set (its ServiceConsumer is Denied or
deleted), the manager only stops reconciling it. It does not release custody,
call a provider, delete Fleet records, or rewrite Machine status, including
for a project with active custody. Its allocations stay in place, and its queued
events and deadlines are dropped. If the project is engaged again,
reconciliation resumes from the retained allocations. Discovery
is observational: the manager adds no ServiceConsumer finalizer, so it never
gates a project's deletion, and it does not confirm platform suspension (it
drops the consumer library's `Paused` status patch, because Fleet implements no
suspension).

## Manager metrics

The manager serves controller-runtime metrics over plain HTTP on port `metrics`
(8080), at `/metrics`. `--metrics-bind-address` moves the port, and `0` turns
metrics off. A deployment can alert on these series:

| Series | Shows |
| --- | --- |
| `controller_runtime_reconcile_total{controller, result}` | Reconciles per controller, by result (`success`, `error`, `requeue`, `requeue_after`) |
| `controller_runtime_reconcile_errors_total{controller}` | Reconciles that returned an error |
| `workqueue_depth{name}` | Keys waiting in each controller's queue |
| `workqueue_longest_running_processor_seconds{name}` | How long the oldest running reconcile has run, so a stuck reconcile shows here |
| `workqueue_unfinished_work_seconds{name}` | Work in progress that has not finished |
| `fleet_manager_unsynced_watch_projects{side, group, kind}` | Projects in which the manager has not yet read a kind it watches. `side` is `project` for engaged projects and `provider` for the provider project |
| `fleet_stranded_servers{state}` | Servers in a state that can keep them out of use, by [state](../docs/development/server-status.md#servers-that-stay-out-of-use). A failed pass keeps the last values |
| `fleet_server_status_last_pass_timestamp_seconds` | When the server status last read every server. 0 on a replica that does not lead, so use the maximum |
| `fleet_delivery_last_pass_timestamp_seconds` | When the custody coordinator last [completed a pass](../docs/operations/site-execution.md#checking-the-coordinator-after-an-upgrade). 0 on a replica that does not lead, so use the maximum |

Only the elected leader runs controllers, so a standby replica reports no
reconciles and no unsynced kinds.

A kind counts as unsynced for a short time after each start. Alert when it
stays so, for example:

```promql
max by (side, group, kind) (fleet_manager_unsynced_watch_projects) > 0
```

held for 15 minutes. Either the kind is not installed there, or the manager
may not list or watch it. The manager's log names the project. The series
covers the first read only: it does not rise again when a permission is
withdrawn or a kind is deleted later.

## Order of CRDs and manager

Install a release's CRDs before its manager. The manager watches every kind
the release defines, in each engaged project and in the provider project.

The other order also works, for an environment that installs the CRDs only
once the manager is ready. The manager logs `if kind is a CRD, it should be
installed before calling Start` with the kind, reports ready, and serves the
other kinds. It looks for the missing kind every 10 seconds and serves it once
it is installed, with no restart. Until then
`fleet_manager_unsynced_watch_projects` counts the projects that lack it.
A project that serves a kind but denies the manager access keeps `/readyz`
failing. A kind that is installed but lacks a field this manager needs is
served with limits: while the Installation definition is an older one, new
installations wait with reason `MachineNotRecorded`, and those already running
finish. v0.0.17 and earlier exit or never become
ready in that order (#701).

## Current readiness boundary

`/readyz` on port `health` (8081) reports discovery and cache health, not
provider readiness. It passes when the provider project's ServiceConsumer cache
has synced, every project with an Active `metal` ServiceConsumer is engaged on
that replica, and every engaged project cache has synced. It never depends on a
provider integration. It also keeps
failing, with an explicit `project discovery is misconfigured` error, while no
Service is registered for `metal.datumapis.com`, or while
`consumerScopedProjection.providerProject` differs from that Service's
`spec.owner.producerProjectRef`: either would engage nothing yet look healthy.
One unreachable
consuming project, or one that does not serve every watched API (Fleet, NSO
networks, quota, entitlements, locations), keeps every replica unready. That
blocks rollouts but not work in other projects.

Readiness does not enable lifecycle effects. Without a provider or production
handlers, which is the production configuration today, every project's
lifecycle handlers stay blocked: no allocation, installation, provider call, or
custody write, and Machines get no Bound, Ready, or phase status. Uncertain
state stays unknown. Only the requested-hardware projector writes, pinning
`status.requestedHardware` and `RequestResolved` in every engaged project.
Production lifecycle handlers remain uncomposed until caller-preserving
admission, durable Milo event adapters, and production providers exist. The
deployment is therefore a functional requested-hardware service and a
fail-closed lifecycle scaffold, not an allocation service.

Provider inventory, MachineOfferings, MachineOfferingAssignments,
MachineProfiles, project-specific role bindings, quota grants, and service
entitlements are environment or provider state. They are not installed by the
production roots. The synthetic overlay and the opt-in
[physical-only staging publisher](../docs/operations/site-execution.md#routing-a-providers-physical-devices)
publish the granted catalog; neither provides production admission. In
particular, the proposal's `ServiceConfiguration.spec.provisioning` example is
explicitly incomplete and source-project-specific, so this bundle does not
invent a publication source or claim that authorization integration exists.
The Fleet Service is registered in `Draft`; promotion to `Published` is a later,
forward-only rollout decision after the production integration and live
acceptance gates pass.

## Metal quota registration migration

The Metal allocation quota uses ResourceRegistration `metal-machines`. The bundle
no longer installs the obsolete `fleet-machines` registration. Previously applied
registrations retain their `kustomize.toolkit.fluxcd.io/prune: disabled` annotation;
removing the manifest does not authorize deletion or settle old obligations.

Before explicitly deleting an existing legacy registration, verify there are no
legacy grants, claims, allowance buckets, or creation policies, and all legacy
allocations have verified release. Never retarget its immutable `spec.resourceType`
or delete a retained MachineAllocation. Environments that have not completed
this audit must retain their existing registration.

Coordinate environment changes before publishing the corrected bundle: publication
patches must target the `metal` Service and ServiceConfiguration, provider inventory
must use `metal.datumapis.com/v1alpha1`, location availability must reference
`metal`, and staff bindings must reference the Metal IAM roles. Gate the manager
on inventory and service availability as well as the Milo configuration. Confirm
old allocations are released immediately before rollout; absence of public
Machines alone does not prove cleanup is complete.
