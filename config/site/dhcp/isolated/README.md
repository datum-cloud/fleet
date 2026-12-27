# Isolated synchronized DHCP consumer

This reusable Kea 3.0.3 profile prepares one disposable synchronized DHCP instance. It is not the existing two-instance public DHCP component, a site producer, or proof of an end-to-end lease. The headless Service creates no public address. The stable instance name is `fleet-dhcp-proof-0`; the real worker enrollment must declare that exact name in `dhcpInstances`.

## Environment contract

Consume this Kustomize base from a pinned Fleet revision. The environment owns the namespace, connectivity policies, and these inputs:

- Override `ghcr.io/datum-cloud/fleet:replace-me` with the reviewed synchronizer image digest using Kustomize images. The placeholder deliberately cannot deploy as provided.
- Generate `fleet-dhcp-proof-settings` with `feed-url`: the real HTTPS origin, whose certificate matches its hostname. Kustomize rewrites the generated ConfigMap reference.
- Generate `fleet-dhcp-proof-base` with `kea-dhcp4.conf`: approved subnet IDs, relay addresses, interface and router options. Use UDP sockets, the UNIX socket path `/run/kea/control/kea4-ctrl-socket`, and non-authoritative operation. Do not supply device reservations or Kea pools that bypass IPAM. Network operations owns this topology, not the generic consumer.
- Provision Secrets `fleet-dhcp-proof-sync` (key `token`) and `fleet-dhcp-proof-feed-ca` (key `ca.crt`) outside Git. The token must match the real feed; the CA must verify it.
- Add a NetworkPolicy that allows the approved relay, DNS and the real feed, as [below](#network-policy). Provide the relay return route and matching producer ingress.

The pinned Kea image requires amd64. Both processes use UID 100/GID 101 with no capabilities and read-only roots. A shared UNIX socket connects the synchronizer and Kea. Leases and runtime state are ephemeral. A socket readiness check is not evidence that synchronization or DHCP has succeeded.

## Network policy

The base ships the NetworkPolicy `fleet-dhcp-proof`, which denies the DHCP Pod all ingress and egress. **An environment that takes this base without its own allow rules has no DHCP from it:** Kea hears no relay and the synchronizer reaches no feed. The Pod still becomes Ready, because readiness checks only the control socket. When you move an existing environment to a revision that has this policy, apply the allow rules first.

Policies add up, so leave the base's policy as it is and add one beside it. Every address here is synthetic; replace all of them:

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: fleet-dhcp-proof-allow
spec:
  podSelector:
    matchLabels:
      app.kubernetes.io/name: fleet-dhcp-proof
  policyTypes: [Ingress, Egress]
  ingress:
    # Requests from the relay, at the source address the Pod sees.
    - from:
        - ipBlock: {cidr: 192.0.2.1/32}
      ports:
        - {protocol: UDP, port: 67}
  egress:
    # Kea answers the relay address inside the request, on port 67.
    - to:
        - ipBlock: {cidr: 192.0.2.1/32}
      ports:
        - {protocol: UDP, port: 67}
    # The cluster's DNS, to resolve the feed's name.
    - to:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: kube-system
          podSelector:
            matchLabels:
              k8s-app: kube-dns
      ports:
        - {protocol: UDP, port: 53}
        - {protocol: TCP, port: 53}
    # The reservation feed.
    - to:
        - ipBlock: {cidr: 198.51.100.10/32}
      ports:
        - {protocol: TCP, port: 8081}
```

A relay may send from one address and name another in the request. Allow the first as ingress and the second as egress. A feed served by Pods in the same cluster needs a `podSelector` and the Pods' port instead of the address block. If those Pods are in another namespace, put a `namespaceSelector` beside the `podSelector` in the same entry, because a `podSelector` alone matches only this Pod's namespace.

The DNS rule covers Pods that ask the cluster's DNS Pods. On a cluster with a node-local DNS cache, allow the resolver address the Pod really uses, the `nameserver` in its `/etc/resolv.conf`, with an `ipBlock` on the same ports.

A client renews its lease by unicast from its own address, not through the relay. With only the rules above that request is dropped, and the client must rebind through the relay later. To let clients renew directly, also allow ingress on UDP 67 from the provisioning subnet. The client sends to the server identifier in its lease, by default the Pod's own address, so that address must also be routable from the provisioning subnet.

NetworkPolicy covers this traffic only within these limits:

- The cluster's network plugin must enforce NetworkPolicy. Where it does not, the port stays open and nothing reports it.
- It applies to the Pod's own network. It would not reliably apply to a Pod on the host network, which the render check refuses, or to an extra interface that another plugin attaches.
- It covers the relayed, unicast UDP that this profile serves. It is no control over DHCP broadcasts, which do not reach the Pod through ordinary Pod networking. Keep them on the provisioning network with the relay and the switches.
- Traffic from the node that runs the Pod is always allowed.
- If a load balancer or node rewrites the source address, the policy may see that address instead of the relay's. Keep the source address, or the rule must allow every client behind the rewrite.
- It matches addresses and does not authenticate the relay.

## Validation and activation

`../isolated-example` is a render fixture with a reserved invalid feed origin and synthetic topology, not a deployable site. Run `bash hack/dhcp/validate-isolated.sh`, which also fails if the base does not deny all traffic, and `bash hack/dhcp/test-transport.sh` from Fleet. The transport test creates and removes only its own Docker resources, exposes no host ports, and verifies status/apply/readback, not a DHCP lease.

The real feed must share the admitted worker journal and boot evidence and enforce synced enrollment and network-boot delivery. See [boot networking](../../../../docs/operations/boot-network.md). Publishing a consumer does not package or supply that producer.

Before activation, prove real operation/IPAM allocation, authenticated feed application for the exact instance, a matching disposable client lease, and withdrawal. The existing `hack/multiplane/run.sh --redfish --synced-dhcp` lab exercises the real IPAM contract, but its native Kea is not this consumer. Validate the composed deployment separately. Never substitute the hand-addressed Kea lab for dynamic allocation proof. Do not activate a real site's relay or boot existing devices as part of this preparation.
