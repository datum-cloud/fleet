# Hardware telemetry reconciliation

This package converges a site's hardware telemetry configuration on the
registered Devices in an explicit inventory scope. It implements the
[architecture](../../docs/enhancements/hardware-telemetry/architecture.md);
the Fleet manager wires it in `internal/manager/hardware_telemetry.go`.

## Enabling

`fleet-manager --hardware-telemetry-config=<file>` enables it. Without the flag
the manager does not register the controller. The file is strict JSON: unknown
fields, trailing documents, and an `authority` different from the manager's own
authority fail startup.

## Configuration reference

| Field | Required | Range | Meaning |
| --- | --- | --- | --- |
| `authority` | yes | 1–253 characters | Project authority; must equal the manager's. |
| `scopes` | yes | at least one | `{project, namespaces}` pairs. Only Devices in these Project namespaces are eligible. Projects and namespaces must be unique. |
| `executor` | yes | | `endpoint`, `caFile`, `certificateFile`, `keyFile` for the exporter's executor listener. All discovery requests go through it; there is no direct BMC fallback. |
| `baselineSecret` | yes | | Immutable operator Secret in `render.namespace` with `config.json`, `collector.json`, and auxiliary files. |
| `desiredSourceSecret` | yes | | Owned output Secret for the exporter. |
| `desiredCollectorSecret` | yes | | Owned output Secret for the Collector. |
| `render.namespace` | yes | DNS label | Namespace of the baseline, outputs, credentials, TLS Secrets, and state records. |
| `render.controllerID` | yes | label value | Ownership label on every output and state record. |
| `render.sourceURL` | yes | HTTPS origin with port | Exporter qualified listener the Collector scrapes. |
| `render.serverTLSSecret`, `render.clientTLSSecret` | yes | | Qualified listener server TLS and Collector client TLS Secrets. All Secret names must differ. |
| `render.serverName`, `render.clientURISAN` | yes | | Exporter server name the Collector verifies, and the Collector's URI SAN the exporter requires. |
| `render.remoteWriteURL` | yes | | Platform Telemetry remote-write ingress. |
| `render.remoteWriteExporter` | no | | Existing baseline remote-write exporter to reuse; its endpoint must equal `remoteWriteURL`. |
| `render.maxSampleAgeSeconds` | yes | 1–600 | Oldest sample the exporter publishes. |
| `reconcileIntervalSeconds` | yes | 1–3600 | Delay between reconcile passes. After a successful pass the controller requeues itself after this interval, so every input change is picked up within one interval. A failed pass returns an error and takes controller-runtime's default exponential backoff; this value does not cap it. |
| `refreshIntervalSeconds` | yes | 1–86400 | How long a target's sensor discovery stays current. A pass skips rediscovery for a target whose inputs are unchanged and whose last discovery is younger than this. Passes run only every `reconcileIntervalSeconds`, so rediscovery happens at the first pass after the target ages out. |
| `discoveryTimeoutSeconds` | yes | 1–120 | Deadline for one Device's discovery. |
| `maxTargets` | yes | 1–255 | Bound on eligible Devices and enabled targets. Exceeding it fails the reconcile. |

## Triggers

One work item covers the whole site. The controller registers one initial event
at startup and then requeues itself after each successful pass. It has no
watches. Each pass lists Devices in every scoped namespace (paged, bounded by
`maxTargets`), reads each scoped Project, and reads the Secrets and ConfigMaps
in `render.namespace`. A change to any of them is seen on the next pass.

Known gap: Fleet's controllers otherwise use watches, not list loops. The
reconciler should watch Devices, Secrets, and owned state records, and requeue
on a timer only for sensor rediscovery, because BMCs have no event source.

## Access

The manager needs `list` on Devices in each scoped namespace, `get` on each
scoped Project in the root control plane, and `get`, `list`, `create`, and
`update` on Secrets and ConfigMaps in `render.namespace`.

## Validation

```sh
go test -race ./internal/hardwaretelemetrycontroller ./internal/hardwaretelemetryintegration
go test -race -run HardwareTelemetry ./internal/manager
```
