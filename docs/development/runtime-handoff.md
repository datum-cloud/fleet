# Scoped DHCP and the powered-off installation checkpoint

This is an opt-in implementation contract, not a staging acceptance report. The
existing disposable-emulator deployment guard remains in place. Physical NSO
attachment is still an assumed integration: its published schema does not yet
offer the `Physical` mode used by Fleet's adapter. A real network-owner transition
backend must be qualified before this path can operate hardware.

## Ownership and input

One isolated Kea DHCPv4 instance serves the proof. Boot and runtime are distinct
subnet scopes; the same physical MAC can occur once in each. The operation owns
the boot address. The existing MachineAllocation interface claim owns the runtime
address; there is no second allocator or DHCP-client resource. BMC configuration
is unaffected.

`DeviceInstallation.spec.runtimeNetwork` pins the runtime scope/subnet ID,
interface, exact claim namespace/name/UID, allocated host address, installation
incarnation, whole-disk by-id path, firmware mode, and canonical OS config digest.
These fields are covered by the existing immutable operation input digest.
The runtime address is verifier input, never a guest static-address substitute.

`allocation.Installation.RuntimeNetwork` passes these inputs through the normal
installation creator. Before creating a boot claim, it durably sets
`fleet.datumapis.com/retain-network-claims=true` on the allocation. Both boot and
runtime claim release paths hold while this annotation is present, including
failed/unknown operations and allocation release. This proof has no automatic
reuse, quarantine, HA, or expiry-driven claim release. Removing the hold requires
separate operator reconciliation; operation completion does not remove it.

Admission requires `Registry.RuntimeNetworkCheck`. The concrete
`nso.CheckRuntimeNetwork(reader, policy)` checks the existing allocation, recorded
claim UID, Machine UID, device incarnation, interface, and current NSO Allocated
condition. `nso.RuntimeReservation` reads the address from that claim. It does not
interpret Prepared or Programmed as switch-transition evidence.

The required trusted policy additionally resolves the actual Installation,
checks the inventory disk-to-by-id mapping, firmware, canonical configuration,
and site-owned scope/subnet mapping. The checker refuses without that policy;
syntax and a caller-supplied disk path are not sufficient authority. NSO claim
lookup must use the authorized project reader, not a synthetic or manually
entered address feed.

## DHCP composition

The existing v1 feed remains boot-only. Scoped feeds use `/dhcp/v2/reservations`
and `/dhcp/v2/applied`, with `Syncer.Version=2`. Each reservation includes scope,
subnet ID, purpose, and owner UID. Boot reservations have expiry; runtime
reservations have no operation expiry. Duplicate MAC/address checks are per
scope, and a subnet ID cannot alias two scopes.

`BootServer.RuntimeReservations` supplies verified allocation-owned reservations;
the same server composes them with active fenced boot admissions. A source error
refuses the feed, preserving the previous Kea configuration. The source must
retain its owned roster and treat missing, unreadable, replaced, or releasing
allocations as unknown rather than silently filtering them into an empty list.
No runtime withdrawal is authorized by this proof.

`BootScope`, `BootSubnetID`, and `DHCPBaseRevision` must agree between BootServer
and worker Config. The base revision is lowercase SHA-256 of the compact
`encoding/json` serialization of the decoded Kea configuration. Scoped feed
revisions cover that digest and every reservation identity. The synchronizer
checks the base digest, selects the explicit subnet ID and containing IPv4
prefix, rejects preexisting reservation writers, external host databases/hooks,
global boot options, runtime boot options, and shared-network layouts, and
applies one composed configuration. Base-only changes also invalidate its local
effective revision. Applied reports echo a feed actually issued to the enrolled
instance. Boot withdrawal checks only the boot scope; retaining runtime on the
same MAC is not a withdrawal failure.

## Fenced execution sequence

For a runtime-enabled installation, the site requires a `RuntimeHandoff` adapter:

1. `Prepare(ctx, work)` durably enrolls the immutable expected assignment before
   publishing a boot reservation or changing power. This is an idempotent step
   under the existing device fence; failure prevents installer effects.
2. The installer runs. `Installed(ctx, work)` must verify the authenticated,
   durably accepted installer receipt and exact expected image/config/incarnation,
   NIC, disk, firmware, root UUID, and newly enrolled SSH host key. Receipt arrival
   alone does not prove power state. BMC readback must independently show Off.
3. The worker journals nonterminal `installer-verified`, closes boot admission,
   proves boot-scope DHCP withdrawal, then requires a fresh runtime reservation
   applied by the single enrolled instance after that checkpoint.
4. `Transition(ctx, work, input)` executes the network owner's explicit transition
   while power remains Off. The step retains intent before sending. An ambiguous
   attempt resumes through `ObserveTransition`, not blind mutation replay.
5. The returned `NetworkTransitionReceipt` must exactly match operation key,
   fence, claim UID, scope/subnet, MAC and address, with a nonempty backend revision
   and readback affirmation. A separate fresh `ObserveTransition` is required
   before disk boot. The backend must enforce the fence and validate the actual
   attachment/logical port against trusted network inventory. It must not emulate
   switching by claim deletion or infer it from routing Programmed status.
6. The worker arms disk boot and powers on once. `VerifyRuntime` requires a fresh
   authenticated challenge against the pre-enrolled SSH host key, matching the
   immutable installation and live DHCP identity. The worker observes power On
   before and after verification and leaves the installed OS On.

The previous one-shot console receipt followed by Off cannot satisfy runtime
verification. Missing receipt, DHCP, transition/readback, enrollment, or runtime
proof holds the operation rather than opening the next gate. Both claims remain.

The adapters can use the runtime proof package's Accepted/Proof records without
duplicating their schemas. They must bind enrollment authorization to the current
admitted operation and fence, never accept expected identity from receipt fields,
and never learn an SSH host key from the first runtime connection.

## Integration boundaries and validation

Command/config wiring must provide the real project-aware runtime source, trusted
admission policy, authenticated enrollment service, pinned SSH verifier, and the
network-owner actuator/readback backend. Empty hooks intentionally refuse runtime
operations. The existing `Allocator.BootNIC` readiness interpretation remains
conservative while boot claims are retained; a later readiness integration must
consume authoritative transition evidence, not simply bypass this gate.

Targeted tests exercise scoped duplicate handling, pinned base revisions,
base-only reapplication, real claim ownership checks, scoped boot withdrawal,
claim retention, preparation failure, exact receipt identity, old Off-proof
rejection, and the full synthetic checkpoint/transition/live-proof sequence:

```sh
go test ./internal/bootnet ./internal/dhcpsync ./internal/network/nso \
  ./internal/allocation ./internal/custody ./internal/api/operations/v1alpha1
go test ./internal/site/redfishwork -run 'TestScoped|TestTransition|TestRuntime' -count=1
```

These tests are not evidence of a built OS image, a qualified switch backend,
live IPAM allocation, or a successful physical installation.
