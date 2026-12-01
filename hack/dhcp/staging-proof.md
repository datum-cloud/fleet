# Isolated staging DHCP proof tools (partial)

`staging-proof.py` is executable Python 3 with no third-party dependencies. It
provides offline input checks, captured IPAM/feed consistency checks and a bounded
fresh DHCP client capture. **It is not an end-to-end cluster proof runner.** No command
creates an operation, claims an address, writes a reservation, deploys a runtime,
or deletes a resource. Exit zero means only the explicitly reported partial check
or capture completed. It never reports installation success or lease revocation.

```sh
python3 hack/dhcp/staging-proof-test.py
hack/dhcp/staging-proof.py preflight --manifest /private/path/reviewed.json
hack/dhcp/staging-proof.py verify --manifest /private/path/reviewed.json --evidence /private/path/export
# Linux only, inside the reviewed isolated client runtime:
hack/dhcp/staging-proof.py probe --manifest /private/path/reviewed.json --evidence /private/path/new-capture
```

## Reviewed inputs

The manifest is a private JSON object with the following required fields. There
are intentionally no default cluster, site, pool, subnet, route, interface or
image values. Example addresses in tests are synthetic documentation addresses.

| Fields | Required values |
| --- | --- |
| `schema` | `1` |
| `context`, `namespace`, `site`, `emulator` | Explicit isolated runtime identities; configured site exclusions are refused |
| `excludedSites` | Required nonempty array of real-site identifiers supplied privately by the operator; case-insensitive substring exclusions for runtime identities and scope reference values |
| `runtime` | `linux-netns-relay` |
| `netns`, `interface`, `mac` | Dedicated `fleet-proof-...` namespace, non-loopback interface, canonical locally administered unicast client MAC |
| `ipamClass` | Reviewed existing provisioning class; no pool is created |
| `ipamScope` | Complete nonempty scope map keyed by role, each reference containing exactly `apiGroup`, `kind`, and `name`; must match the claim scope exactly |
| `seconds` | Probe deadline, integer 1–120 |
| `reviewedCommit` | Reviewed 40-character lowercase commit SHA |
| `isolated`, `syntheticEmulator`, `noPhysicalHosts`, `noPublicDHCP` | Explicit `true` attestations |
| `relayReturnRouteReviewed`, `directRenewalRouteReviewed` | Explicit `true` attestations |
| `expectedInstances` | Nonempty exact enrollment instance-name array, no duplicates |
| `images` | Object with `worker`, `emulator`, `kea`, `synchronizer`, `client`, each a full image reference with `@sha256:` digest |
| `artifacts` | Object with `topology`, `emulatorConfig`, `keaConfig`, `enrollment`; each has `path` and lowercase `sha256` digest |

Artifact paths resolve relative to the manifest. Do not commit private inputs.
Preflight checks artifact bytes and pin syntax, **not reviewer approval, deployed
image identity, API permissions, network isolation or route reachability**. Those
remain execution prerequisites for the responsible operator. The topology review
must exclude physical BMCs, real hosts, public DHCP, real-site routers and switch ports,
and prove both the relay return path and direct server-identifier route. Ordinary
Pod broadcast is not a valid path to the prepared Kea UDP listener.

Run `probe` only within that reviewed Linux runtime with `ip`, `readlink`,
`tcpdump`, `udhcpc` and `/bin/true` installed and appropriate namespace/capture
privileges. The tool does not enter an image itself or verify running image pins.
The named namespace must already exist, differ from the caller's network
namespace, and contain the specified UP interface with the exact MAC. The tool
does not create or modify namespaces, interfaces, addresses, routes or firewall
rules. A name and attestations alone cannot establish isolation.

## Captured input contract

`verify` reads these local exports (each at most 8 MiB):

- `operation.json`: actual DeviceInstallation API object, including immutable
  `spec.bootNetwork`, metadata UID/timestamp and `status.admission.fence`.
- `claim.json`: actual IPClaim for `<operation-name>-boot`, with operation label,
  class/scope, allocator-selected address (no `spec.address`), Delete reclaim
  policy, Bound status, address, exact `/32`, pool and bound allocation reference.
- `allocation.json`: referenced actual IPAllocation, its Claim purpose, Ready
  status, claim back-reference, pool, address and exact `/32`.
- `boot-summary.json`: allowlisted worker admission fields `operation`, `fence`,
  `mac`, `address`, `created`, `published`, `expires`. Export only those fields;
  never copy the boot token, seed or receipt into this summary.
- `dhcp-applied.log`: retained producer JSONL with `at`, `instance`, `feed`, as
  written by the real authenticated feed handler. Retired/rejected contacts
  cannot establish applied or withdrawn reservations.

The verifier checks exact address and fence correlation, canonical feed revision
hashes, an applied admission feed during the admission window, and a latest
post-publication withdrawal feed from every expected instance. It does not
authenticate exports or prove their collection provenance, custody, handoff,
historical Device reservations, Kea configuration, packets or client outcomes.
It reports these limitations as `notProven`. Keep source exports, Kubernetes UIDs
and resourceVersions, timestamps, operation/custody/handoff IDs, feed revisions,
Kea configuration/lease state and packet captures together in private evidence.

The existing feed must remain the genuine TLS endpoint
`GET /dhcp/v1/reservations`, with bearer authentication and
`X-Fleet-DHCP-Instance`. Never use insecure TLS, pass tokens on command lines,
print kubeconfigs, or substitute a fake feed. This tool does not fetch the feed;
adding read-only authenticated collection is remaining work.

## Client evidence and remaining orchestration

`probe` starts an owned packet capture before bounded `udhcpc` acquisition. It
writes `client.log`, `client.pcap`, `capture.log` and `probe.json` into a new private
directory. Python opens the PCAP before starting tcpdump and supplies its stdout
descriptor, allowing tcpdump to drop privileges without reopening a private path.
Capture diagnostics use a separate log. It preserves all files on failure and stops only its own child process
groups. It never deletes Kubernetes resources, a claim, a lease or a namespace.
An udhcpc error, timeout or absence of a lease is **not** interpreted as denial:
the capture may expose no relay, dropped replies, an invalid subnet or no server.
Repeated probes require new directories. They must be bracketed with a working
admitted-client positive control and correlated server/relay captures before
negative outcomes can be asserted. PCAPs and logs are private evidence; inspect
before sharing. There is no automated packet assertion yet.

The hook is `/bin/true`, so the client does not configure its leased address or
routes. This tests fresh acquisition only. Real T1 renewal requires keeping a
client alive with the lease configured and capturing a unicast DHCPREQUEST with
`ciaddr` and a matching ACK. Relayed T2 rebind requires separate broadcast/relay
packet evidence. A second fresh acquisition or relayed rebind must never be
reported as T1 renewal. The runner does not implement either renewal assertion.

A complete runner still needs reviewed synthetic emulator packaging, isolated
relay/client return routing, and real admission orchestration:
`fleet-multiplane admit-install -config <private-config>` must use
`Allocator.Install` and custody delivery; then `fleet-multiplane site-worker`
must consume the real delivered handoff. Do not invoke a unit admission helper,
`lab open -address`, manual reservations or fake installer completion. The
repository's state-only `fake_virsh.py` can model BMC effects but does not prove
installer success. Producer and worker must share actual journal/boot evidence.

The remaining end-to-end assertions are unknown-MAC denial, exact claim-address
lease acquisition, direct T1 renewal, separately classified relayed rebind, and
no **fresh grant** after every expected Kea instance applies withdrawal. A
deadline can withdraw the reservation while custody outcome remains unknown:
retain the claim and recovery hold until recovery establishes release safety.
Reservation withdrawal does not revoke an existing lease. No automatic claim
deletion or cleanup-by-label sweep is provided. A future runner must record
ownership by exact UID before cleaning only its own safely releasable resources.

Related contracts: [boot network proposal](../../docs/enhancements/boot-network/README.md),
[existing local full harness](../multiplane/run.sh), and
[DHCP client lab](../boot-network/kea-lab.sh) (client mechanics only).
