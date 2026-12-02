# Go runtime installation: experimental v3 boot-evidence checkpoint

The Go package/type names and `spec.runtimeV2` field are historical names. Their
experimental wire contract now accepts **v3 only**, with the immutable
`debian12-amd64-uefi-boot/v1` evidence profile. Old config, receipt, acknowledgment,
proof and challenge versions are rejected, not upgraded. Retained admissions,
operation identity prefixes, boot purposes and delivery paths use new namespaces;
old v2 records must never be interpreted as v3 evidence.

## Reduced MVP evidence

The installer verifies the complete downloaded artifact and archive before disk
effects, applies the admitted configuration, and requires command success, sync,
successful unmount and disk flush before reporting `installation: flushed-unmounted`.
It no longer traverses the entire installed tree twice or claims filesystem
readback verification. The receipt remains an installer assertion.

The fresh pinned-host-key proof observes the installation/configuration identity,
root UUID, writable ext4 root and whole-disk ancestry, boot ID, Debian 12 identity,
x86_64 architecture and UEFI presence. Image/config digests are retained identity
metadata, not measured OS integrity or Secure Boot attestation. The executor must
independently establish firmware disk boot without installer media; the SSH proof
alone cannot establish this. Proof-key access is not management-key access.

Runtime route, DNS, address and rendered-file equality observations are removed.
`networkQualified` is explicitly false. The configuration compiler and renderer
remain because they own approved installation inputs, not runtime qualification.
Detailed network acceptance and uncertain-outcome recovery remain operator work.

**No operation success or readiness follows from this reduced proof.** Custody
rejects success evidence for `runtimeV2`, even with legacy completed-step names,
until an attributable operator-acceptance policy and typed completion gate exist.
No such policy is implemented here. Existing `OutcomeUnknown` and `RecoveryHold`
semantics retain uncertain work; there is no new `NeedsOperatorRecovery` enum,
automatic replay, lease-expiry takeover or repair-and-accept settlement shortcut.
Guest execution authorization is fixed after its one pre-effect check; local
cancellation, operation deadlines and disk safety guards remain required. Source
approval withdrawal blocks future admissions, not an already admitted execution.
Server/admission integration still needs the audit described below. All old image/VM evidence predates
this contract and requires rebuild and independent requalification.

This describes an implemented, locally tested integration increment, **not an
enabled physical installation path or hardware acceptance report**. The Fleet API,
custody admission, retained site assignment, protected delivery/enrollment handlers,
and receipt/runtime verifier share the v3 contract. An explicit public PXE handler
seam also serves the Go live payload, separately from private delivery. Production route registration,
source approval resolution, and a qualified private bootstrap transport are still
required. The executor refuses experimental effects rather than falling through to v1.

## Guest authorization and remaining integration audit

The guest validates exact retained configuration, artifact, machine NICs and the
explicit disk allowlist before effects, then calls `Installer.AuthorizeExecution`
once. The delivery callback requires exact admitted-document equality. Preparation
uses retained disk handles and local cancellation checks per chunk. Identity and
activity observations occur at disk/stage boundaries and before formatting; they
do not call remote authorization. No periodic lease or revocation window is added.
Source approval withdrawal is intended to block future admissions only. Explicit
cancellation and existing operation deadlines are separate execution controls.

Server retention uses `runtime-admissions-v3-fixed-authorization`. Operations
already present in legacy `runtime-admissions-v3` are refused for re-retention;
legacy downgrade denial remains. There is no automatic migration or public API
change. `RuntimeAuthorityV2.Current` preserves operation/custody checks but no
longer requires or invokes `CheckSources`; that field remains for compatibility.
The source checker at admission, `Registry.RuntimeV2Check`, remains mandatory.

Enablement still requires authenticated deadline propagation and proven exclusion
of a prior guest before replacement execution. Guest `Expected` currently lacks
the admitted deadline; one initial validation plus a local context does not
propagate remote cancellation or the server's deadline. Server refusal cannot
prove a disconnected guest stopped writing. Custody fences, single-writer
ownership and uncertain-operation recovery remain required; no automatic replay
or lease-expiry takeover follows. The unwired Linux disk backend remains gated
on immutable handle/hotplug and exclusive-writer qualification. Local mock tests
make no hardware claims.

## Implemented boundary

- `DeviceInstallation.spec.runtimeV2` carries `configDigest`, canonical `config`
  JSON text, retained `networkInput` JSON text, and `proofAddress`. The optional
  input preserves v1 behavior. The existing immutable-spec CEL rule covers the
  exact scalar texts; these are not preserve-unknown objects whose nested fields
  could escape CEL equality. Each text is bounded, and contract validation limits
  the serialized whole spec to the existing 16 KiB site assignment budget.
- `internal/runtimeinstallv2/contract.go` strictly decodes the texts, recompiles
  host-network configuration, and requires exact canonical config equality and
  digest. It binds the image digest, whole-disk identity, firmware, installation
  incarnation, permanent boot MAC, static proof address, and rendered network
  bytes. V2 requires one target disk, boot networking and NetworkBoot delivery;
  mixed v1 runtime networking or customer bootstrap inputs are refused.
- `internal/custody/kinds.go` validates the retained Device identity and calls the
  mandatory `Registry.RuntimeV2Check` before admission. `CoordinatorOptions`
  exposes this hook; the absence of an actual source checker refuses admission.
  Reduced boot evidence cannot satisfy installation success; operator acceptance
  policy and its completion gate remain unimplemented.
- `RuntimeAdapterV2.Retain` validates exact inputs and current authority, then
  stores an immutable assignment in `runtime-admissions-v3-fixed-authorization`.
  Existing operations in legacy `runtime-admissions-v3` cannot be re-retained;
  legacy downgrade denial remains, without automatic migration. `Store.RetainRecord`
  serializes writes with the Device lock, requires the current equal fence and
  operation/custody authority even on retries, and fsyncs durable state. Conflicting retries fail.
  The guest operation identity hashes both Device identity and assignment key;
  delivery/enrollment paths cannot collide merely because two Devices reuse an
  operation name and fence.
- `RuntimeInstallerDeliveryV2` serves HTTPS-only, bearer-authenticated config and
  rootfs GETs. Authorization requires a retained assignment plus an unexpired,
  open, matching-fence Boot record with the distinct
  `protected-runtime-installer-v3` purpose. Paths, method and query are restricted.
  Rootfs bytes are opened without following the final symlink, bounded, and
  checked against the pinned digest before delivery. Operation/custody authority
  is rechecked before output. These server checks do not revoke admitted source
  rights or establish that an already running guest has stopped.
- `RuntimeEnrollmentHandlerV2` uses the same operation-scoped capability, repeats
  authorization under the Device fence lock immediately before durable receipt
  commit, and supports exact retry after reopening the receipt store. Operation
  cancellation, expiry, closed boot capability, changed fence and conflicting
  receipts refuse; source approval withdrawal is not execution revocation.
- `RuntimeAdapterV2.Installed` checks receipt integrity against the exact retained
  admission. `VerifyRuntime` verifies the authenticated SSH proof using the pinned
  receipt/config/address and rechecks authority after verification. Neither alone
  establishes physical disk-boot selection or boot-capability withdrawal.
- `BootServer.RuntimeV2` optionally delegates only `/pxe-v3` requests to
  `RuntimePXEServerV2`. The legacy script bytes and legacy artifact routes remain
  unchanged. The new public script uses Go live `vmlinuz`, `initrd` and
  `filesystem.squashfs`, not the legacy `kernel`/`installer.gz`/`rdinit` flow.

The handlers and adapter are library integration points, not registered routes in
`cmd/fleet-multiplane`. No production code mints a v3 Boot capability here.
Synthetic Boot records and source approvals appear only in tests. The existing
acceptance-server is a guest protocol reference, never Fleet's authority.

## Public PXE bundle and selection

The public handler accepts HTTPS GETs only. `/pxe-v3/boot.ipxe` is a credential-free
chain to `/pxe-v3/${net0/mac:hexhyp}/boot.ipxe`; the MAC routes a request but is not
authentication. Per-MAC selection requires one unambiguous open same-device Boot
record with the v3 purpose, installer phase/mode, equal local fence, unexpired
deadline, immutable retained inputs and the mandatory current-authority checker.
The admitted image must equal the configured public bundle identity. The handler
checks all three artifact hashes and repeats current selection before output.
An active legacy boot or ambiguous active record for the MAC refuses selection.

Artifact URLs are
`/pxe-v3/artifacts/<manifest-sha256>/<artifact-sha256>/<fixed-name>`. They contain
no capability and may be read without an active operation; closing an operation
revokes boot selection/private enrollment, not public content. Every artifact
response checks the pinned manifest and requested file hash. Files are bounded,
regular, opened without following the final symlink, and served from the same
descriptor that was hashed. The configured artifact directory and its ancestors
must be operator-controlled and immutable while serving; hashes are not filesystem
write protection. There is no directory browsing or caller-selected file path.

No bearer, private CA, bootstrap document, seed, receipt, operation key or private
delivery URL is rendered into the chain, boot script or public URLs. The source
bundle must itself be reviewed as credential-free; the handler does not establish
that an arbitrary binary has no embedded secrets.

### Explicit public-manifest derivation

`Containerfile.go-v2` exports a **five-file** `SHA256SUMS` covering
`fleet-installer-go-amd64.iso`, `vmlinuz`, `initrd`, `filesystem.squashfs`, and
`packages.tsv`. Do not point this handler at that manifest and silently drop
entries. The handler deliberately accepts only this exact three-line form, in
order, with lowercase 64-digit hashes, two ASCII spaces, and a final LF:

```text
<kernel-sha256>  vmlinuz
<initrd-sha256>  initrd
<squashfs-sha256>  filesystem.squashfs
```

Preparation precedes publication and is not a request-time transformation:

1. Verify the full export manifest against its approved build digest, then verify
   every one of its five files. Retain the full manifest/build provenance.
2. Into a new public-only directory, copy only the three fixed live artifacts and
   write their verified digest lines in the exact order above. Retain the mapping
   from the approved full-export digest to this derived manifest digest.
3. Publish this as an explicitly approved **new public-bundle identity**. Pin its
   exact manifest SHA-256 in DeviceInstallation `spec.image.digest` and its name
   in `spec.image.name`; configure `RuntimePXEServerV2.Image` to that same
   `name@sha256:digest`. Never reuse the full-export digest for changed bytes or
   rewrite an already admitted operation. The installed OS rootfs remains pinned
   independently by `runtimeV2.config.imageDigest`.

The [offline Go preparer](../../hack/runtime-install-delivery/prepare-pxe/README.md)
implements the verification and derivation in steps 1–2. It verifies all five
source files, copies only the three public artifacts into a new directory,
reports both manifest digests, and installs the completed manifest last. It
requires operator-controlled stable directories and immutable inputs; failed
partial outputs remain for inspection, and crash-durable publication is not
claimed. Image approval, publication and production configuration in step 3
remain external prerequisites. Neither the preparer nor this handler supplies
them. Malformed, extra, duplicate, reordered, traversal and noncanonical manifest
entries refuse even if an operator pins their digest.

## Existing current-operation authority

`RuntimeAuthorityV2.Current` in
`internal/site/redfishwork/runtimeauthority_v2.go` resolves objects through an
operator-selected provider `client.Reader`. Trusted Authority/Project aliases
must match the retained network Device identity; request input cannot select an
API server. This reader must provide fresh authoritative reads, not an arbitrarily
stale informer cache. The implementation checks:

1. Current DeviceInstallation spec digest, Device reference, installation UID
   label, admission fence, running phase and deletion state. Status must match
   the exact retained snapshot, input digest, fence, admitted time and deadline;
   the object's UID must be present and creation must not postdate admission.
2. Current Device UID, active lifecycle, retained generation and boot interface
   MAC; the operation's Device UID label must agree.
3. Current DeviceCustody verified state, Device UID label, active operation,
   fence, exact input digest/snapshot, admitted time, running phase and deadline.
4. A final custody check after the operation and Device observations.

These are current operation/custody checks, not repeated source approval checks.
`CheckSources` remains a compatibility field and is neither required nor invoked.
Admission must still use the mandatory source resolver before retaining execution
rights. Missing admission source authority is a refusal, not permission to trust
compiled JSON. API reads cannot stop already transmitted installer code or an
in-flight BMC command: the effect executor still needs proven guest exclusion,
deadline propagation and durable reconciliation of uncertain outcomes.

## Source authority still required

`hostnetwork.Assignment.GrantRef` is currently a nonempty opaque string. There is
no production Grant API/store/controller behind it. A valid compiler output or
the Device's observed MAC list does not prove provider approval of static host
topology, physical network provenance, claim retention or destructive disk use.
Do not invent an object in a resolver or map this field to a v1 claim silently.

The next source-resolution implementation needs the following **proposed typed
contract**, backed by explicitly chosen existing owners or separately reviewed
new APIs, before any production checker is registered:

| Source | Minimum retained identity and current checks | Owner/store |
| --- | --- | --- |
| Provider host approval | Device namespace/name/UID, approved topology and disk mapping revision/content digest, installation incarnation and permitted operation, expiry/revocation revision | Provider approval writer and durable API are not defined yet; inventory observations alone are insufficient |
| Physical network provenance | Typed network reference, UID, immutable configuration revision/digest; prefix, gateway, DNS, attachment and address-family policy must agree with compiled input | Network owner's source API must be identified; no PhysicalNetwork API exists in the current Fleet API tree |
| Address claim/allocation | API group/version/kind, namespace/name/UID for both objects, current binding UID, owner identity, current ready/bound state, address/family/class/scope/network identity, deletion and revocation state | Direct IPAM APIs exist; a static-runtime approval/ownership resolver is not implemented |
| Retention/approval relationship | Typed approval reference/UID/revision linking Device, installation, operation and claim/allocation; durable hold before first effect; source withdrawal blocks future admissions without invalidating retained execution or prematurely releasing addresses | Claim and provider approval owners need an agreed durable release protocol; `GrantRef` is not that protocol |

`hostnetwork.Identity` currently carries authority/project/namespace/name/UID and
revision, but not API group/version/kind. A next version or separately typed
retained authority envelope must add those distinctions rather than infer them
from arbitrary names. Resolve the revision against its authoritative source and
retain the approved content digest; do not treat a resourceVersion string as a
portable numeric ordering. Existing Fleet OperationReference carries kind/name,
not object UID: admission identity is name plus coordinator fence. Normal
same-name recreation has no matching admission status and is refused. Explicit
retention of the admitted operation UID is still needed for an independent UID
check; creation time and exact status checks do not replace that stronger binding.
Every resolver must reject missing/deleted/recreated objects, mismatched bindings,
changed approved content, revoked approval or unheld claims. Approval must be
written by its actual owner, not by the site executor validating its own request.

### Reusable APIs versus new API work

`internal/bootaddress/bootaddress.go` already reads
`ipam.miloapis.com/v1alpha1` IPClaim and IPAllocation with typed identities and
operation ownership. This is a concrete base for direct IPAM lookup and binding
checks, but its current claims authorize **boot** addresses. Static runtime claims
need their own documented ownership and retention relationship; allocation alone
does not approve a host topology.

`internal/network/nso/runtime.go` resolves MachineAllocation.Status.Network and
NSO NetworkInterfaceClaim UID/labels/current Allocated condition for the existing
IPv4 DHCP path. That is genuine v1 authority, not authority for static bonds,
VLANs or v2 provider-host policy. The existing runtime hold is useful precedent,
not an implicit migration. `cmd/fleet-multiplane/runtime.go` is likewise DHCP/v1
specific and must not be reused by relabeling its output.

No ad hoc public source CRD is added in this checkpoint. The next stage should
first select the provider/network approval owners and their API schemas, then
implement the typed retained source envelope and resolver with fake-client tests
for revision changes, UID recreation, revocation, retention loss and custody
changes during source reads. Production admission must use that concrete
resolver; Current continues checking retained operation/custody authority.

## Transport and physical-effect stage

Installation uses the [selective upstream execution boundary](installation-actions.md):
Fleet owns authority and verification; a selected backend owns disk preparation,
rootfs extraction and bootloader mechanics. The current backend uses Debian
utilities. Unmodified Tinkerbell actions are not integrated or qualified, and
HookOS adoption is a separate investigation. No Tinkerbell control plane is
introduced by this boundary.

After real sources are available, implement and qualify a v2-specific transport
preflight and executor. The new public PXE handler is only a library seam; it
does not install or authenticate a firmware bootloader, configure DHCP/TFTP,
or register a production listener. Deliver
the CA, expiring bearer and operation binding through a separately authenticated
private bootstrap channel; no secrets in DHCP, TFTP, public payloads or URLs.
HTTPS URLs and server-side hashing do **not** authenticate code executed by
firmware or initramfs. The actual bootloader, kernel, initrd and squashfs trust
chain must be qualified independently, especially with Secure Boot disabled.
Private-media confidentiality alone cannot make an untrusted installer safe.

Preflight must also bind the approved disk serial/WWN/size/by-id identity to the
actual Redfish physical boot target. Generic `Hdd` boot override alone is not
proof that firmware will boot the disk the guest installed. Installer UEFI
`--removable --no-nvram` fallback does not establish that mapping. Before boot,
media insertion, power changes and disk selection, check retained operation/custody/fence
authority and journal intended effects; reconcile uncertain outcomes on restart.
Keep runtime claims held until boot withdrawal, installed-disk-only boot and
authenticated runtime proof have been durably established.

SRV3's read-only investigation found disabled remote media; it did not establish
absence of hardware support. Secure media protocol/CA validation, private
bootstrap access and disk selection still need qualification. This code does not
enable media, choose a disk, access hardware or deploy anything. The existing
`FLEET_REDFISH_CONSOLE` configuration requirement is unchanged: removing it before
a real private v2 transport exists would not make the physical path usable.
The initial read-only provider observation found no approved `spec.interfaces`
on the active SRV3 Device. A subsequent explicit operator-authorized update
populated the four retained host NIC observations at Device generation 5, using
their Redfish interface names under the separate
`fleet-operator-srv3-interfaces` field manager. A server-side dry-run confirmed
that a conflicting non-forcing NetBox apply is rejected. This approves inventory
entries, not a firmware boot-port selection, ETH-port mapping or network profile.
Current authority still requires an approved boot-interface/MAC match; discovery
must not automatically promote observations into approval.
A boot pool's familiar name likewise does not prove the physical subnet
or real IPAM ownership; placeholder staging pools must not be treated as evidence.

## SRV3 disk intent: not yet executable

The operator selected a single boot disk, not a mirror, and requested erasure of
both Kingston OS drives. The integration plan assigns these observed identities:

| Observed drive | Intended role |
| --- | --- |
| Kingston SEDC2000BM8960G `50026B7687AED227` | Erase and install the boot OS. |
| Kingston SEDC2000BM8960G `50026B7687AED210` | Erase and leave unused; no filesystem, mount, or mirror membership. |
| Four Samsung MZQL23T8HCLS-00A07 drives | Untouched; outside the destructive target set. |

Each Kingston was observed as 960197124096 bytes. These observations and this
document are not executable authority, a guest by-id mapping, or proof of firmware
boot selection. Revalidate exact Device and disk identities and retain the
authorized destructive target set through Fleet before effects. Do not infer
permission for another disk from matching model, size, discovery order, or an
existing partition UUID.

The experimental installation contract still accepts exactly one `TargetDisks`
installation destination. An optional, digest-bound `diskPreparation` plan now
retains that destination and at most one explicit `EraseOnly` target, with exact
logical and physical identities and per-target completion evidence. Its mock-tested
engine overwrites and reads back each target's full addressable range before
installing on the boot target. The command-line installer has no qualified native
preparation backend and therefore refuses such plans before destructive effects;
this two-drive plan is not yet executable. See the
[implementation boundary](../../internal/guestinstall/README.md#bounded-installation-disk-preparation).
It must not be bypassed with an untracked extra wipe or a second OS installation.
Uncertain erasure must retain the operation's recovery obligations and prevent
success. Partition-table or filesystem-signature removal is not secure erasure
and must not be reported as sanitization. No erasure or installation is recorded
by this planning decision.

## Local verification

Run from the repository root with the shared acceptance cache:

```sh
GOCACHE=/private/tmp/fleet-acceptance-go-cache go test ./internal/api/operations/v1alpha1 ./internal/runtimeinstallv2 ./internal/site/redfishwork ./internal/site ./internal/custody ./internal/multiplane ./cmd/fleet-multiplane
GOCACHE=/private/tmp/fleet-acceptance-go-cache go test -race ./internal/site/redfishwork ./internal/site -run 'TestRuntimeV2|TestStaticV2|TestRetainRecord' -count=1
GOCACHE=/private/tmp/fleet-acceptance-go-cache go vet ./internal/runtimeinstallv2 ./internal/site/redfishwork ./internal/site
```

The tests cover the real Go guest document decoder, exact retained configuration,
authenticated delivery denial cases, current provider custody, durable enrollment
retry and local concurrent retention. Guest regressions cover one pre-effect
authorization, initial refusal with zero disk writes, cancellation midstream,
constant stage inspection counts, disk substitution/alias/activity refusal and
failure refusal before enrollment or poweroff. Callback/lock ordering tests do
not establish remote guest exclusion or deadline enforcement.
They do not prove a deployed listener,
production source approval, physical transport, firmware disk selection or a
complete Fleet-driven hardware installation. The integration fixture uses
explicitly enabled dual-stack IPv6; it does not claim that leaving kernel IPv6
enabled implements a disabled-IPv6 policy.
