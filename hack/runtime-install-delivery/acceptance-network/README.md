# Static dual-stack network acceptance checks

This Go package checks a **synthetic DFW3-shaped topology**, not DFW3 site
configuration or hardware qualification: one untagged 802.3ad bond containing
at least two physical members and one tagged VLAN on that bond, each with static
IPv4 and IPv6. All target addresses and VLAN parameters come from retained v2
configuration. The shared fixture uses documentation addresses and a synthetic
VLAN tag; none are actual DFW3 allocation or switch facts.

## Integration interface

Import `go.datum.net/fleet/hack/runtime-install-delivery/acceptance-network`
(package `acceptancenetwork`) from the opt-in acceptance harness. This is a
library, not an installation controller or standalone CLI.

1. `DecodeConfig(raw)` rejects oversized, unknown-field, duplicate-field,
   noncanonical-field-name and malformed JSON, then validates the v2 config and
   pinned renderer file digests. Retain the original admitted config digest;
   decoding is not admission or authorization to contact a machine.
2. `Targets(config)` validates the supported acceptance shape and returns every
   static address, sorted by binding then address. It does not select just one
   convenient address or discover targets from ambient configuration.
3. `CheckLive(ctx, accepted, config, proofSigner)` uses the existing
   `runtimeproofv2.Accepted` enrollment, including its original receipt bytes and
   hash. Supply the dedicated proof signer explicitly, never a management signer
   or SSH agent fallback. The underlying v2 verifier validates that signer,
   checks receipt integrity, pins the enrolled Ed25519 host key, creates a fresh
   cryptographic nonce per target, and connects to each numeric target on TCP 22.
   Each connection has the existing eight-second timeout; pass a bounded context
   to limit the entire run. No shell commands or host configuration writes are
   performed apart from invoking the restricted proof command.
4. Retain both the returned `Report` and error. `runtimeReachability: verified`
   means **all configured static addresses answered the authenticated v2 proof
   in one boot with distinct challenges**. Exact addresses/prefixes, routes,
   metrics, on-link flags, DNS ordering/search domains, topology and rendered
   file hashes must match the retained configuration. Errors and cancellation
   leave the aggregate `unknown`, with a failure and any preceding successful
   observations. Start/end timestamps and config digest accompany the report.
   Never turn a partial report into success or general network readiness.

The v2 contract and guest observer remain authoritative; see
[runtimeproofv2](../../../internal/runtimeproofv2/README.md) and the
[retained integration and physical-effect prerequisites](../../../docs/development/runtime-handoff-v2.md#transport-and-physical-effect-stage).
Passing tests with an injected verifier only exercises aggregation, not real
connectivity. SSH success proves checker-to-host reachability, not guest-originated
traffic through each intended gateway or functional DNS resolution.

## Independent LACP evidence is mandatory

The existing runtime proof **does not establish negotiated LACP**. A declared
802.3ad mode, rendered network files, member identities and reachable IPs are not
evidence that all members negotiated or forward through the intended switches.
Every report therefore retains LACP and topology in `unverified`.

`CheckLACPSnapshot(network, snapshot, bootID, now, maxAge)` is a separate, pure
consistency check for independently collected observations. It requires a fresh
same-boot snapshot, a nonzero unicast partner system, all retained physical member
MACs exactly once, distinct valid partner ports, one positive aggregator ID and
synchronized/collecting/distributing state on every member. Invalid or ambiguous
retained physical identities fail closed. Pass the boot ID from the successful
runtime report and an operator-selected positive freshness bound. No collector
or authenticated evidence channel is implemented here; callers must retain the
source identity, raw observation, timestamp and approved switch/port mapping.

A successful helper call is **not** a topology or hardware qualification and does
not remove report gaps. Do not manufacture a snapshot from desired configuration.
Require independently observed host bond state and switch-side LAG/port evidence
bound to the same device/boot and approved topology before any qualification.
Also require tagged/untagged traffic evidence, member failure/recovery, firmware
boot/fallback transition, guest-originated IPv4/IPv6 routed probes, DNS queries,
independent management login and proof-key shell/forwarding-denial tests.
Installation custody, claim authorization, disk boot and later reboot remain
outside this package. No live infrastructure access is authorized by these tests.

## Focused synthetic validation

From the repository root:

```sh
go test ./hack/runtime-install-delivery/acceptance-network -count=1 -v
go test ./internal/runtimeproofv2 -run 'TestPinnedSSHAndProofKeySeparation|TestProofExactNetworkAndNoDHCP' -count=1 -v
go test ./internal/guestproof ./internal/networkd -count=1
```

The acceptance tests cover exact targets and rendered digests, config rejection
before verification, address/route/DNS/topology drift, nonce replay, boot changes,
partial reachability, cancellation (including the final proof), management/proof
key separation and invalid LACP snapshots. The existing transport test uses a
loopback SSH server to exercise the pinned host key and proof signer. Those are
synthetic checks, not real DFW3 networking, negotiated LACP or a VM boot result.
