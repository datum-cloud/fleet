# Real site producer for an isolated DHCP proof

This opt-in base runs the existing Redfish boot service and authenticated DHCP feed against the actual worker's shared journal and boot evidence. It does not create admissions, worker assignments, IPAM claims, or installer-success evidence. No default overlay includes it.

Use the Go-only `fleet-site-runtime` image built by `build/site-runtime.Dockerfile`, pinned by digest through `FLEET_SITE_IMAGE`. It includes the existing `fleet-multiplane` executable, but no shell, QEMU, libvirt, host sockets, or installer artifacts. This image supports the Redfish Go roles; it is not the privileged local-VM runtime image. Packaging alone does not establish that a worker is enrolled or running.

## Required environment inputs

- An isolated namespace and a disposable emulator identity, never an existing physical server.
- `fleet-site-state`: the **same PVC used by the real worker**, with `journal`, `boot-evidence`, and `artifacts` subdirectories. Provision the test-owned directories for UID/GID 65532 and run the test worker with that identity. Do not change ownership of another site's retained state. The journal mounts read-only in the producer; only the real worker writes admissions. Boot evidence is shared writable state.
- Pinned, verified kernel/initrd/checksum artifacts in `artifacts`, matching the real operation image. The boot service verifies these; no dummy artifact or fabricated completion substitutes for them.
- `fleet-site-runtime` ConfigMap, key `boot-origin`: the approved reachable boot origin. Discover the isolated Service's allocated IP when preparing the runtime; do not choose a site address in this base.
- `fleet-site-redfish-enrollment` ConfigMap, key `enrollment`: the exact real worker enrollment, `dhcp: synced`, and `dhcpInstances: [fleet-dhcp-proof-0]` when using the isolated consumer. Targets must reference only the disposable emulator. A mismatched instance set is not accepted.
- `fleet-site-delivery` ConfigMap, key `methods`: the same real network-boot offer used by the worker. This base deliberately supplies no offer.
- `fleet-site-dhcp-sync` Secret, key `token`; `fleet-site-dhcp-feed-tls` Secret, keys `tls.crt`, `tls.key`, and `ca.crt`. The isolated consumer's Secret names differ: provision matching token and CA contents through environment-managed secret references, never Git. The server certificate must match the feed origin used by the consumer.
- NetworkPolicy admitting only the test consumer to TLS port 8081 and the test client/relay runtime to boot port 8080, with the necessary return paths. No public Service, host networking, or host ports are included.

The source, producer, and consumer remain inactive until these inputs and real worker delivery are reviewed. A listening feed with an empty journal is not an integration proof. An actual worker may power off and reset its target before opening the test window, so accepting a real Device here is unsafe.

## Outcome boundaries

The proof must correlate a real operation with its bound IPAM claim, open worker admission, authenticated feed revision, Kea application, and DHCP packet exchange. Test unknown-client denial, acquisition, renewal, and a fresh attempt after withdrawal. Removing a reservation does not revoke an existing lease. Deadline-induced withdrawal does not establish completed installation, settled custody, or permission to delete the claim: uncertain worker effects retain custody and address ownership until recovery is resolved.

An isolated cluster pass does not validate any real site's relay, WAN route, or physical client path. Nothing in this preparation changes those systems.
