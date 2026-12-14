# Hardware telemetry exporter template

`disabled` is a template for the site's [hardware exporter](../../docs/enhancements/hardware-telemetry/exporter.md),
the local Fleet overlay on the upstream `idrac_exporter`. No deployable root
includes it. It renders a zero-replica Deployment, a ClusterIP Service, and two
NetworkPolicies. It creates no Secret, namespace, enrollment, or scrape
resource.

```sh
kubectl kustomize config/hardware-telemetry/disabled
go test ./config/hardware-telemetry
```

## What the template contains

- One container with the raw HTTP listener and `/healthz` on port 9348. The
  Service exposes only that port.
- The configuration Secret `fleet-hardware-telemetry-config`, mounted read-only
  at `/run/telemetry` with only its `config.json` key.
- Two NetworkPolicies: ingress to port 9348 from an operator scraper and egress
  to the BMC gateway and DNS, and ingress to the gateway from the exporter. The
  selectors, namespace and gateway ports are specific to one environment. Replace
  them in the deploying repository.
- An intentionally invalid image. The publish workflow builds
  `ghcr.io/datum-cloud/fleet-hardware-telemetry` for `linux/amd64` and
  `linux/arm64` from `build/hardware-telemetry.Dockerfile` on `main` and release
  tags. The deploying repository sets the image by digest.

The [collector contract](../../third_party/idrac_exporter/README.md) defines the
configuration, listeners and admission store.

## What an operator must add

The template runs only the raw listener. To run the current exporter, with the
Fleet manager's [telemetry configuration](../../internal/hardwaretelemetrycontroller/README.md)
and the Collector, the deploying repository must add:

1. **Admission store.** A volume on durable storage with one writer, mounted for
   the exporter, with the store directory initialized offline. See the
   [admission store](../../third_party/idrac_exporter/README.md#admission-store).
   Never delete the store to clear a block.
2. **Listeners.** Container and Service ports 9349 (qualified HTTPS, for the
   Collector) and 9350 (executor HTTPS, for the Fleet manager), with matching
   ingress rules for only those callers. Set `qualified_listener` and
   `executor_listener` in the baseline `config.json`.
3. **TLS Secrets.** A server certificate and client CA for each HTTPS listener,
   mounted read-only. The Collector and the manager use different client
   identities.
4. **Targets.** At least one target in the baseline with its `physical_uuid`,
   and the manager's generated exporter output delivered in place of the
   baseline `config.json`, with its assignment files, so the mounted Secret must
   not be limited to one key.
5. **Volume ownership.** Keep the admission store's `0700` directory and `0600`
   file modes. Consider `fsGroupChangePolicy: OnRootMismatch` so the kubelet
   does not widen them on start.

Credentials and pins reach the manager through protected Secrets, never through
Git. Then set replicas to one. `/healthz` reports process health, not BMC
collection or readiness.

## Scrapes

`operator-scrape.yaml.example` shows raw operator diagnostics. It is not part of
the kustomization. Keep Project and tenant labels absent from it; Project
attribution happens only in the Collector.

## Changes and removal

Configuration is read once. Apply new output by replacing the Secret and
restarting the single exporter; `Recreate` keeps two replicas from holding
credentials at once. A refused credential blocks that server in the admission
store until an operator acts, and a restart does not clear it. To disable
collection, set replicas to zero and remove the scrapes, and keep the store.
Stored history is not removed.
