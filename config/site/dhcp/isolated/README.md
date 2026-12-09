# Isolated synchronized DHCP consumer

This reusable Kea 3.0.3 profile prepares one disposable synchronized DHCP instance. It is not the existing two-instance public DHCP component, a site producer, or proof of an end-to-end lease. The headless Service creates no public address. The stable instance name is `fleet-dhcp-proof-0`; the real worker enrollment must declare that exact name in `dhcpInstances`.

## Environment contract

Consume this Kustomize base from a pinned Fleet revision. The environment owns the namespace, connectivity policies, and these inputs:

- Override `ghcr.io/datum-cloud/fleet:replace-me` with the reviewed synchronizer image digest using Kustomize images. The placeholder deliberately cannot deploy as provided.
- Generate `fleet-dhcp-proof-settings` with `feed-url`: the real HTTPS origin, whose certificate matches its hostname. Kustomize rewrites the generated ConfigMap reference.
- Generate `fleet-dhcp-proof-base` with `kea-dhcp4.conf`: approved subnet IDs, relay addresses, interface and router options. Use UDP sockets, the UNIX socket path `/run/kea/control/kea4-ctrl-socket`, and non-authoritative operation. Do not supply device reservations or Kea pools that bypass IPAM. Network operations owns this topology, not the generic consumer.
- Provision Secrets `fleet-dhcp-proof-sync` (key `token`) and `fleet-dhcp-proof-feed-ca` (key `ca.crt`) outside Git. The token must match the real feed; the CA must verify it.
- Restrict ingress to the approved relay, and egress to that relay, DNS and the real feed. Provide the relay return route and matching producer ingress. The base intentionally does not invent environment-specific NetworkPolicy selectors.

The pinned Kea image requires amd64. Both processes use UID 100/GID 101 with no capabilities and read-only roots. A shared UNIX socket connects the synchronizer and Kea. Leases and runtime state are ephemeral. A socket readiness check is not evidence that synchronization or DHCP has succeeded.

## Validation and activation

`../isolated-example` is a render fixture with a reserved invalid feed origin and synthetic topology, not a deployable site. Run `bash hack/dhcp/validate-isolated.sh` and `bash hack/dhcp/test-transport.sh` from Fleet. The transport test creates and removes only its own Docker resources, exposes no host ports, and verifies status/apply/readback, not a DHCP lease.

The real feed must share the admitted worker journal and boot evidence and enforce synced enrollment and network-boot delivery. See [boot networking](../../../../docs/operations/boot-network.md). Publishing a consumer does not package or supply that producer.

Before activation, prove real operation/IPAM allocation, authenticated feed application for the exact instance, a matching disposable client lease, and withdrawal. The existing `hack/multiplane/run.sh --redfish --synced-dhcp` lab exercises the real IPAM contract, but its native Kea is not this consumer. Validate the composed deployment separately. Never substitute the hand-addressed Kea lab for dynamic allocation proof. Do not activate a real site's relay or boot existing devices as part of this preparation.
