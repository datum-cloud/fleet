package hostnetwork

// Integration boundary
//
// The proposed Device/PhysicalNetwork API is represented here as typed compiler
// input, deliberately not registered as a served resource yet. Existing Device,
// installation, allocation and custody contracts remain unchanged. Registration
// of public fields must accompany admission and retained-input plumbing so that
// older executors cannot silently ignore topology.
//
// Compile accepts only static ProviderHost bindings, two/four-member 802.3ad
// bonds, physical or bond VLAN parents, and static IPv6 with RA/SLAAC/DHCP off.
// The guest configuration has no claim policy: addresses are resolved CIDRs;
// IPv6.Addresses is an empty array. IPv6.RA is absent for Ignore. Accept and
// nonnil RA controls are rejected until explicitly qualified. Omitted IPv6 is
// explicitly Disabled. DNS order is preserved; empty contributions add nothing.
// Equivalent route destinations across links are rejected conservatively.
//
// Retained records must live in protected storage; they contain provider and
// IPAM identity evidence and are not public boot artifacts. Canonical bytes
// must be retained before admission, rather than recomputed during retries.
// Integration still needs trusted evidence readers, address-use authorization,
// revocation checks, durable claims, custody/fence binding, boot-network
// preparation, renderer/version/file digest binding, proof and cleanup. Neither
// Compile nor Canonical provides any of those authorities or effects.
//
// Verify this foundation with: go test ./internal/hostnetwork
