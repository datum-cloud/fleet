# Static host-network compiler

`Compile` is a pure resolver over supplied typed evidence, not a provider API
reader or an authorization decision. Source identity, ownership, grants and
revocation must be authenticated and rechecked by the caller before effects.

Omitted IPv6 intent retains `Mode=Disabled`; the compiler does not silently
reinterpret that request. A renderer may refuse policies it cannot implement.
The Debian 12 static renderer refuses kernel IPv6 disable until a complete
per-link disable mechanism is implemented and qualified.

For an IPv4-addressed binding whose kernel IPv6 remains enabled, callers can
explicitly request `Mode=Enabled`, DHCP/SLAAC false, RA `Ignore`, no IPv6 static
addresses, and link-local `Enabled` or `Disabled`. This is not kernel IPv6
disable. No IPv6 gateway route is inferred from an unused physical-network
subnet, and explicit IPv6 routes without an assigned IPv6 address are refused.
At least one static address across the binding remains required. Static IPv6
assignments still require link-local `Enabled`; dynamic IPv6 is unsupported.

The existing omitted-IPv6 and dual-stack compiler golden files remain unchanged.
Run `go test ./internal/hostnetwork ./internal/networkd ./internal/runtimeproofv2`
from the repository root to check resolution and renderer compatibility.
