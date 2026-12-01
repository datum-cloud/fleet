# Static guest runtime witness

`guestproof` observes the installed static dual-stack network and root disk. It
returns an untrusted `fleet-runtime-proof/v2` document only after comparison with
retained configuration. The remote `runtimeproofv2` verifier must independently
check the enrolled host key, fresh nonce, accepted receipt, and exact configuration.
This is an observational SSH witness, not hardware attestation or installation
permission. It neither modifies the host nor starts a background agent.

Build the Linux binary for the image architecture:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o fleet-runtime-proof ./cmd/fleet-runtime-proof
```

The image builder must place that binary at
`/usr/local/libexec/fleet-runtime-proof`. The proof authorized key must use
`restrict,command="/usr/local/libexec/fleet-runtime-proof"`; management keys remain
separate. The binary accepts no arguments. The SSH client requests exactly
`fleet-runtime-proof-v2 <64 lowercase hexadecimal nonce>`. OpenSSH supplies
`SSH_ORIGINAL_COMMAND` and `SSH_CONNECTION`; the server-local address must be an
address in the retained bindings. Both peer addresses and both ports are parsed.

The installer writes canonical `runtimeproofv2.Config` bytes without a newline to
`/etc/fleet-runtime-proof/config.json`, and a closed `guestproof.Identity` JSON
object to `/etc/fleet-runtime-proof/identity.json`:

```json
{"schema":"fleet-runtime-identity/v2","rootUUID":"12345678-1234-1234-1234-123456789abc","disk":"/dev/disk/by-id/synthetic-static","installationIncarnation":"synthetic-static-1","imageDigest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","configDigest":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}
```

The identity digest values above are illustrative, not valid installation evidence.
The actual config digest hashes the retained canonical bytes. Version mismatches,
unknown or duplicate contract keys, changed rendered hashes, missing or ambiguous
observations, competing network files or drop-ins, dynamic leases, and network or
disk drift all fail without a proof. Native rendering independently checks file
hashes. Physical mapping uses `ethtool -P` permanent MACs even when bond members,
bond, and VLAN share an operational MAC. Exact static routes include their on-link
flag and metric. Both address families must have exactly the Linux policy rule
baseline in order: priority 0 lookup local, priority 32766 lookup main, and
IPv4-only priority 32767 lookup default, each with source `all`. Missing commands,
extra rules, selectors, actions, or unknown rule fields fail closed.

Kernel route exceptions match complete type/table/scope/source/metric tuples:
IPv4 connected routes in main, local and broadcast routes in local (metric zero),
IPv6 connected routes in main (metric 256), local routes in local (metric zero),
and multicast ff00::/8 in local (metric 256) on IPv6-enabled bindings. Loopback
exceptions are restricted to the corresponding standard 127/8 and ::1 tuples.
IPv6 link-local unicast routes require the retained policy and an address from
the address observation; an arbitrary fe80::/10 destination is insufficient.
Resolver ordering is checked.

Required Linux observation utilities are `ip`, `ethtool`, `resolvectl`, `findmnt`,
and `lsblk`, at the Debian paths in the implementation. Commands have a three
second deadline, the executable has a fifteen second observation context, and
files, command output, and the proof are limited to 262144 bytes. Success is one
JSON line; any failure is `{"error":"proof-unavailable"}` with exit code 1.
Native route fields outside the supported static profile fail closed. This may
require explicit parser qualification for other iproute2 versions. The accepted
kernel tuple fixtures are synthetic, not a live Debian/kernel qualification.
Kernel exceptions validate observed routes rather than require every possible
kernel-generated route to be present. Observations are sequential snapshots,
not an atomic forwarding-state attestation; this does not inspect firewall, BPF,
or other packet-processing state.

Tests use injected filesystem and command observations, including dual-stack bond
and VLAN fixtures with shared operational MACs. They do not change host networking,
run hardware commands, or demonstrate real hardware qualification:

```sh
go test ./internal/guestproof ./cmd/fleet-runtime-proof
```

Build wiring, image installation, and live disk/reboot/physical LACP qualification
remain the integration owner's responsibilities. The v1 proof path is unchanged.
