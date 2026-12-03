# Static networkd renderer

`Render(hostnetwork.Resolved) (map[string][]byte, error)` validates and renders the
bounded Debian 12 static topology without host inspection or filesystem effects.
`Digests(hostnetwork.Resolved) (map[string]string, error)` derives SHA-256 hashes of
those exact bytes. `Version` identifies the rendered format; changing file bytes
requires a new renderer identity and qualification. The current output matches
the historical `hack/runtime-os-proof/networkd-golden.json` fixture exactly.

The renderer supports permanent-MAC physical matching, two/four-member 802.3ad
bonds, VLANs, static dual-stack addresses, explicit routes and DNS. DHCP, SLAAC and
RA acceptance are rejected. Nil optional slices and empty slices both mean no
entries. Inventory interface names are metadata, not kernel interface names.
Validation rejects unusable IPv4 network/broadcast hosts and gateways, assigned
host gateways, conflicting routes/DNS, and unsupported topology or IPv6 policy.
Typed Go input cannot contain arbitrary JSON fields; external JSON decoders must
separately reject unknown and duplicate fields.

## IPv6 policy boundary

Only `IPv6.Mode=Enabled` is supported, including an IPv4-only address assignment
with explicit `LinkLocal=Disabled`, DHCP/SLAAC disabled and RA ignored. This
means IPv6 remains enabled in the kernel; it does not promise an IPv6-free link.
The disposable Debian 12 guest exposed the kernel-local multicast route
`ff00::/8` even with `LinkLocalAddressing=no`, `IPv6AcceptRA=no` and `DHCP=no`.
Those networkd settings are not a kernel IPv6 disable mechanism.

`IPv6.Mode=Disabled` therefore fails closed before returning any files or
digests, including when another binding has a supported policy. The renderer
does not rewrite the requested policy, modify sysctls, or relax guest proof.
Compiler output that defaults omitted IPv6 policy to Disabled, including the
retained hosting fixture, cannot be installed through this renderer. Callers
must explicitly authorize a supported policy rather than silently substituting
Enabled for Disabled; existing disabled configurations fail validation too.

This rejection preserves `fleet-networkd/debian12-static-v1` and the exact bytes
of supported configurations, including the retained dual-stack golden. Future
Disabled support requires a scoped kernel-disable mechanism covering physical
and virtual link creation and boot ordering, a new renderer identity for changed
output bytes, updated retained render digests and pinned image/install artifacts,
and qualification across installation, disk boot and reboot. No such mechanism
or runtime qualification is implemented by this bounded refusal.

Run `go test ./internal/networkd ./internal/runtimeproofv2`. Tests consume retained
JSON fixtures directly in Go; no Python runtime or test dependency is required.
Rendering proves neither authorization nor installed/runtime state.
