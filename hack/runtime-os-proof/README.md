# Minimal installed-disk OS proof

Experimental amd64 Debian Bookworm profile, not a qualified image or production
handoff. The base digest deliberately matches `../local-vm/Containerfile`'s
installer lineage. Unlike that lab's ephemeral runtime, this installs an ext4
root, GRUB, Debian kernel/initramfs, systemd PID 1, systemd-networkd DHCPv4 and
OpenSSH. There is no permanent Fleet service, callback daemon, static fallback,
copied installer lease, automatic runtime shutdown, or customer administration
key. The only remote capability is a read-only proof command.

## Build and local validation

From the repository root:

```sh
sh hack/runtime-os-proof/build.sh /absolute/output-directory
PYTHONDONTWRITEBYTECODE=1 python3 -m unittest discover -s hack/runtime-os-proof -p 'test_*.py' -v
```

Build requires Docker Buildx, amd64 execution or emulation, network access to
Docker Hub and signed Debian package repositories, and several GiB of free
builder space. Output is a real `rootfs.tar.gz` and `SHA256SUMS`. It includes the
kernel, generated initramfs, GRUB tools and runtime dependencies, not a bootable
raw disk or ISO. The provisioning program below creates that bootable disk.
Keep the output outside the repository; record its exact SHA-256 in admitted
configuration. Do not rebuild between approval and installation.

The base OCI digest is pinned; Debian packages are resolved from mutable signed
Bookworm repositories. `/etc/fleet-runtime-proof/packages.tsv` records package
versions. Builds are repeatable procedures, **not bit-for-bit reproducible**;
package repository snapshots, toolchain pinning, source attestations, firmware
qualification and signing remain future work. Archive checksum validation is
integrity, not provenance: only an already authorized artifact may be installed.
The installer trusts its admitted archive as root code.

## Installer inputs and effects

Run only in a trusted, ephemeral Debian amd64 installer environment, never in a
running customer's OS. It requires root, Python 3.11+, `sfdisk` (Debian `fdisk`),
`lsblk`, `blkid`, `blockdev`, mount/umount, GNU tar, `mkfs.ext4`, `mkfs.vfat`,
`ssh-keygen`, `udevadm`, systemd power control, `/proc`, `/sys`, `/dev`, and enough
RAM/storage for extraction. The installer must already have its own authorized
connectivity and the required enrollment adapter. This directory does not wire
PXE/media delivery, installer networking, admission, or authenticated enrollment
into Fleet. Existing BusyBox installer entrypoints cannot directly execute it.

```sh
python3 hack/runtime-os-proof/install.py \
  --config /run/private-install.json \
  --rootfs /run/rootfs.tar.gz \
  --enroll /absolute/authenticated-enrollment-adapter \
  --erase-disk
```

`contracts.schema.json` defines inputs, receipt, successful proof and error
response. Inputs are exactly `installationIncarnation`, `imageDigest`, `nicMAC`,
`verifierPublicKey`, `disk`, and `firmware`. The digest is the rootfs archive
SHA-256. The verifier public key is a bare Ed25519 key with no options or comment.
The MAC is an explicit stable lowercase unicast hardware MAC; it must identify
exactly one non-enslaved physical/virtual hardware NIC in the installer. Disk
selection requires a whole-disk `/dev/disk/by-id/` path and at least 4 GiB;
mounted partitions and active mappings are refused. Firmware must be explicitly
`bios` or `uefi`; no hardware mode detection is claimed. Configuration canonical
bytes are sorted-key compact JSON followed by LF; `configDigest` hashes those
exact installed bytes. The expected allocated address is **verifier-only input**
and is neither accepted nor written as guest configuration.

The installer destroys the selected disk, creates GPT BIOS-boot, EFI and root
partitions, installs the rootfs and selected bootloader, and generates a unique
Ed25519 SSH host key on the target. No host private key leaves the target. It
syncs, unmounts, flushes block buffers, drops installer page cache, remounts
read-only and checks all installed file hashes, symlink targets, owners and
modes, including EFI files. This is filesystem readback, not a physical media
durability or firmware boot assertion; BIOS boot sectors are not independently
readback-verified. Errors must be treated as unknown, not readiness. There is no
resume journal: do not retry a failed installation automatically.

### Required enrollment adapter

The adapter receives one argument: a mode-0600 JSON receipt path under `/run`.
It must use the **authenticated installer channel**, bind the exact receipt to
the already admitted operation, installation incarnation, device and current
fence, compare expected image/config/MAC/disk, and durably enroll the public host
key before returning success. It must never accept a receipt based on console
output, unauthenticated HTTP, or runtime SSH TOFU. Exit zero is the adapter's
explicit durable acknowledgement; nonzero or 120-second timeout prevents the
planned power transition. No example stub is provided because a no-op would
silently turn off authentication. Transport implementation is an integration
requirement, not existing behavior claimed by this profile.

The integration supplies `cmd/fleet-runtime-enroll` as such an adapter; compile
and install it in the trusted installer and point `--enroll` to its absolute
binary path. Its private `/etc/fleet-runtime-enroll/config.json` contains
`endpoint`, `token`, `caPEM`, and `expected` (including a string-valued `fence`).
Keep that file and all endpoint/credential values outside public artifacts.
The adapter's explicit-CA HTTPS, no-redirect and exact-receipt acknowledgement
contract is separate from this profile; end-to-end enrollment is not validated
by the profile tests.

Receipt `fleet-installer-receipt/v1` contains the incarnation, image/config
digests, `hostPublicKey`, `rootUUID`, selected `disk`, `nicMAC`, `firmware`,
`readback: verified`, and `nextPowerAction: Off`. It is generated after readback
and before poweroff. Its last field is intent, not an observed power state.
Only after adapter acknowledgement does the installer unmount, sync and request
`systemctl poweroff`, **never reboot**. The caller must independently observe Off,
revoke installer boot authority, select persistent disk boot, and authorize a
separate On operation. A lost receipt/ack/power observation remains unknown.

## Runtime verification

Use the enrolled public key in a dedicated known-hosts file and the separately
held verifier private key. Do not use agent forwarding, password fallback or
TOFU. A verifier should dial only the expected allocated DHCP address, bind its
SSH host-key lookup to the enrolled installation identity (for example with
OpenSSH `HostKeyAlias`), impose a connection/read deadline and a 16 KiB response
limit, then send:

```text
fleet-runtime-proof <64 lowercase hexadecimal nonce characters>
```

The authorized key has `restrict` and a fixed command; sshd also globally forces
the same command and disables shell access, forwarding, PTY, user environment,
user rc, password and keyboard-interactive authentication. The Python command
uses isolated interpreter mode and does not evaluate the requested command.
The challenge is parsed exactly. Execution is bounded to eight seconds and
returns one JSON line of at most 16384 bytes; failures return nonzero, normally
`{"error":"proof-unavailable"}` (a hard timeout may have no response).

`fleet-runtime-proof/v1` includes the nonce, incarnation, image/config digests,
boot ID, root filesystem UUID/source/type/options and selected disk, NIC
MAC/name/index, current DHCPv4 lease address/prefix/server/lifetime, current
IPv4 routes, and SSH's current local connection address. It refuses missing
leases, ambiguous MACs, wrong root UUID/parent disk, or a connection not arriving
at the selected NIC's currently configured lease address. It requires a finite,
positive kernel `valid_life_time` no greater than the DHCP lease's configured
`LIFETIME`. The lease file must be younger than that configured lifetime and
not dated more than five seconds in the future; clock discontinuities therefore
fail closed. `dhcp.lifetimeSeconds` is the **remaining kernel address lifetime**
at observation, encoded as a decimal string, not the configured lease duration.
`routes` retain the native `ip -j` object shape; the DHCP server field may be null.
These are live local observations, not TPM attestation or a lease-server claim.

The caller must compare every admitted identity/digest, enrolled root UUID and
MAC, nonce, expected allocated address and connection-local address, and expected
routes/prefix. Reject unknown schemas, malformed, oversized or stale responses.
Then observe a DHCP renewal over the required lease interval and independently
reboot via the approved power path. A second fresh nonce must yield a different
boot ID with the same installation, image/config, root and enrolled host key.
OpenSSH and systemd-networkd remain running; no runtime reboot/power command is
exposed through the verifier account. Failed verification grants no readiness.

## Deliberate limits and validation status

This minimum profile supports exactly one untagged hardware NIC; no bond, VLAN,
bridge, VRF, LACP, static routes or guessed first-interface selection. Confirm
actual topology before use; do not assume standalone attachment. Selecting a
bond member is refused. Wired topology needing bonding requires a separate
reviewed attachment profile rather than opportunistic network changes.

Secure Boot, encrypted disks, firmware packages for unsupported NICs, customer
bootstrap, credential rotation and production hardening are not implemented.
The root-only forced proof command is an intentionally narrow staging account,
not a general login. Removing it after qualification is a separate lifecycle
decision. Public artifacts contain no environment-specific operational details.

Fifteen local unit tests pass, covering configuration rejection, deterministic
digests, forced SSH restrictions, bounded nonce/lease input, readback metadata,
selected-NIC observations, wrong connection/disk, missing/stale/future leases,
expired/static address lifetime rejection,
and simulated boot-ID changes with stable installation identity. JSON Schema
validation additionally runs when `jsonschema` is installed (it was available
for local validation); this is not a guest runtime dependency. Actual image
build was attempted but blocked by a full local Docker filesystem (zero free
space); apt signature verification failed, and was not bypassed. No installed
guest boot, renewal, reboot, firmware or authenticated enrollment integration
has been validated. Clear capacity through the environment owner, rebuild and
run the complete external acceptance sequence before admitting this profile.
