# Device hardware publisher

`cmd/fleet-device-hardware-publisher` re-exposes qualified readings that are
already stored in an operator Prometheus-compatible store as the two Device
hardware families, for the Device's inventory-owning Project. It reads
inventory, reads stored source samples, and writes nothing else. The product
view is in the [publisher enhancement](../../docs/enhancements/hardware-telemetry/publisher.md).

Status: implemented with synthetic API and source tests. Not deployed and not
runtime-qualified. The [image](../../build/device-hardware-publisher.Dockerfile)
is published by the [publish workflow](../../.github/workflows/publish-device-hardware-publisher.yml).

Writer overlap: the Collector rename path that the Fleet manager configures
emits the same two families. Both writers exist in the tree, and the project has
not decided which one stays. See
[the dual-writer gap](../../docs/development/README.md#explicit-gaps).

## Interface

`GET /metrics` on `--listen-address` (default `:9090`) returns Prometheus text
with the original stored sample timestamps. `--config` is required. Unknown
flags, positional arguments, a missing file and a malformed address fail
startup. The family and label set is defined by
[`internal/devicehardwaremetrics`](../devicehardwaremetrics/README.md). The
process adds no Go, process or diagnostic families and performs no hardware
access.

## Configuration

Strict JSON, at most 1 MiB, read at startup and again before and after each
publication. Any byte change fails closed until restart. Mount it read-only,
apart from the reader credentials. A fresh process starts a new observation
session; nothing is queued or backfilled.

| Field | Meaning |
| --- | --- |
| `miloKubeconfig` | Reader kubeconfig for the root HTTPS endpoint, with certificate verification and a client certificate or bearer token. Exec plugins, basic auth and impersonation are rejected. |
| `project`, `namespace` | The inventory-owning Project and the namespace holding its Devices. |
| `projectUID`, `projectAuthority` | Deployment pins. The authority must equal the verified root URL host. Neither replaces reading the Project. |
| `prometheusURL` | Base URL of the source store, HTTP or HTTPS, without userinfo, query, fragment or an `/api/v1` segment. The publisher appends `/api/v1/query`. |
| `job`, `cluster` | Exact source selectors. |
| `timeoutSeconds` | 1–30. One budget for the whole scrape across all Devices. |
| `maxSampleAgeSeconds` | 1–600. |
| `maxResponseBytes` | 1024–8388608 per source response. |
| `devices` | 1–32 mappings: `name`, `uid`, `physicalID`, `targetID`, `instance`, `revision`, `evidenceRef`, `qualifiedAt`, and 1–8192 `sensors`. Names, UIDs, physical IDs and target IDs are unique. |
| sensor | `family`, `component` (0–4095, explicit and stable), `id`, `name`, `units`, `context`. Fan units are `rpm` with empty context; temperature units are `celsius`. |

`evidenceRef` is an audit reference, not a signature. The publisher cannot
check what it points to.

## Behavior

- Inventory is read with uncached typed GETs of the named Project and each
  Device. Name, namespace, UID, resourceVersion and deletion state are checked,
  and every source read is followed by fresh reads. A changed resourceVersion
  rejects the batch. Only `get` on the Project and the named Devices is needed.
- One bounded instant query per Device selects raw samples by `job`, `cluster`,
  `instance` and `device_uid`. The response must be a matrix of stored samples.
  The latest `up`, collection success, coverage and collection start must share
  the same stored timestamp. A sensor is emitted only when its own latest
  sample has that timestamp.
- Missing and non-finite values are omitted; zero and negative Celsius survive.
  There is no interpolation.
- The first successful observation returns an empty 200 and starts a random
  process-local session. Earlier samples are never backfilled.
- Any collection, authority or configuration error returns 503 with no metrics
  and invalidates the session. Concurrent scrapes get 503. Nothing cached is
  re-stamped.
- The final inventory read is not atomic with the HTTP output. A change between
  them is not detectable without an ownership epoch, which the APIs do not
  supply.
- Retained history is authorized by Project name, as for every other metric. A
  reused name can read earlier history.

## Deployment

The deploying repository owns the Deployment, the read-only configuration, the
reader credentials, the Service on port 9090 and the NetworkPolicy. Allow
ingress only from the operator scraper, and egress only to DNS, the Milo API
endpoint and the source store. Scrape with `honor_timestamps: true` and do not
attach or override any product label. Deploy the image by digest.

## Validation

```sh
go test -count=1 -race ./internal/devicehardwarepublisher ./internal/devicehardwaremetrics ./internal/hardwaremetrics ./cmd/fleet-device-hardware-publisher
go vet ./internal/devicehardwarepublisher ./internal/devicehardwaremetrics ./cmd/fleet-device-hardware-publisher
```

Tests use synthetic servers. They do not establish real qualification,
deployment, query isolation or hardware freshness.
