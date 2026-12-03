# Sole telemetry request executor: minimum implementation

This is implemented locally and covered by synthetic tests, not deployed or
qualified for production. Activation remains disabled; srv3 remains excluded
from rollout. The independent inventory poller is unchanged.

## Ownership and request path

The Fleet manager retains inventory selection, credentials/trust resolution,
discovery traversal and parsing, UUID verification, stable sensor mappings, and
paired desired configuration. It sends each discovery GET to the existing
exporter over a separate manager-authenticated mTLS listener. It cannot fall back
to direct BMC requests when the exporter is unavailable. The direct `Discover`
library entry point remains available to synthetic tests and older standalone
library callers; the manager uses `DiscoverUsing` with the remote executor.

The exporter executes discovery GETs and raw/qualified scrape GETs through the
same per-physical-UUID admission store. This is a request-execution interface,
not another inventory poller, service, or mapping writer. The manager supplies
the exact URL, BMC credentials, and verified SPKI pin for discovery. Only bounded
HTTPS Redfish GETs are accepted, without redirects. The Collector continues to
receive only scrape/forwarding configuration and no BMC credentials or manager
client key.

Before sending a BMC request, the exporter synchronously persists its binding,
input digest, revision and `InFlight` state. It records completion after reading
the bounded response body. HTTP 401/403 becomes `Denied`; transport or incomplete
body execution becomes `Unknown`. Both states, and an interrupted `InFlight`,
block subsequent discovery and scrapes across restarts and configuration changes.
Missing state or an unenrolled UUID is not permission. Concurrent requests for
one device are rejected; another enrolled device can continue. A request already
cancelled before admission has no effects and does not poison an allowed record.
Fresh BMC connections prevent implicit reused-connection GET retries.

## Required configuration (not rollout instructions)

All files below are operator-managed protected files outside Git. UUIDs and
hostnames in these examples are synthetic. Existing exporter configurations
must be migrated explicitly; there is no implicit enrollment on startup.

The source configuration requires durable state and a `physical_uuid` on every
target, including preserved raw targets. Qualified assignments must match it:

```json
{
  "admission": {"directory": "/var/lib/fleet-telemetry/admission", "store_id": "site-a"},
  "executor_listener": {
    "listen": "0.0.0.0:9350",
    "certificate_file": "/run/executor/tls.crt",
    "key_file": "/run/executor/tls.key",
    "client_ca_file": "/run/executor/ca.crt",
    "client_uri_san": "spiffe://fleet.example.invalid/manager"
  }
}
```

This is a fragment to merge with the existing source configuration, not a full
target configuration. Add `"physical_uuid":"11111111-1111-4111-8111-111111111111"`
to the corresponding synthetic target. Fleet's renderer adds this field for
generated targets and preserves the operator-supplied listener/admission settings.
Use a different listener/manager client identity from the Collector scraper.

Manager telemetry configuration gains:

```json
{
  "executor": {
    "endpoint": "https://exporter.example.invalid:9350",
    "caFile": "/run/executor-client/ca.crt",
    "certificateFile": "/run/executor-client/tls.crt",
    "keyFile": "/run/executor-client/tls.key"
  }
}
```

Enabling manager telemetry without a valid executor configuration fails startup.
The exporter endpoint is `POST /execute`, available only on its opt-in mTLS
listener, not the raw or qualified scrape listeners. Missing credentials or a
different client URI SAN is rejected before execution.

An operator creates a private `0700` durable directory and supplies a protected
enrollment file with `directory`, `store_id`, and an `enrollments` array:

```json
{
  "directory": "/var/lib/fleet-telemetry/admission",
  "store_id": "site-a",
  "enrollments": [{
    "scope_id": "11111111-1111-4111-8111-111111111111",
    "physical_uuid": "11111111-1111-4111-8111-111111111111",
    "state": "Unknown"
  }]
}
```

`fleet-hardware-telemetry --initialize-admission=/private/enrollment.json` is an
explicit offline initialization command; it does not start listeners or contact
BMCs. It refuses an existing state file. Scope ID equals canonical physical UUID
for this minimum implementation. `Allowed` requires explicit operator approval;
do not infer it from inventory registration or a changed password. Preserve known
denials as `Denied`, and uncertainty as `Unknown`. No reset, recovery, or
incremental enrollment command is implemented. Never remove state to clear a
block. The directory must survive workload restarts and have one exporter owner;
an in-process mutex and exclusive directory lock enforce single-host access.

## Validation and deferred work

```sh
go test -race ./internal/hardwaretelemetryadmission ./internal/hardwaretelemetryexecutor ./internal/hardwaretelemetrydiscovery ./internal/hardwaretelemetrycontroller ./internal/hardwaretelemetryrender ./internal/hardwaretelemetryintegration ./internal/manager
sh hack/build-hardware-telemetry.sh /absolute/private/output/fleet-hardware-telemetry /path/to/pinned-upstream-checkout
bash hack/validate-doc-links.sh
git diff --check
```

The build helper tests the materialized upstream overlay with the race detector
and builds the exporter. Tests use local synthetic HTTP/TLS servers, not BMCs.
They cover shared denial blocking, missing state, persistence failures, interrupted
completion, restart behavior, per-device concurrency, authenticated execution,
and manager no-fallback behavior. Existing discovery/renderer tests retain sensor
mapping and Collector credential separation checks.

Deferred: distributed/HA fencing, rollback-resistant storage and disaster
recovery, explicit unblock/re-enrollment workflow, certificate hot reload,
additional diagnostics and performance tuning, automatic configuration delivery,
deployment manifests, and live customer-query acceptance. A local file checksum
does not prevent an operator or storage system restoring an older valid snapshot;
single-host locking does not fence separate volumes or remote exporters. These
limitations are not production-readiness claims. No rollout is authorized by this
implementation.
