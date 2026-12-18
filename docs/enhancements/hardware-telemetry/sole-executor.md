# Sole telemetry request executor: minimum implementation

This is implemented locally and covered by synthetic tests, not deployed or
qualified for production. Activation remains disabled; no Device is included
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

Enrollment binds each UUID to one exact HTTPS BMC origin and lowercase SHA-256
SPKI pin. Discovery input and raw/qualified target configuration must match both;
the admission gate also checks the actual request origin and Host before changing
state. A mismatch makes no outbound request and leaves the record unchanged.
Two UUIDs cannot enroll the same origin or SPKI pin, even through different
gateway routes or DNS aliases. Startup also rejects snapshots with duplicate
pins. Devices sharing a TLS key cannot be enrolled independently; operators must
resolve that identity ambiguity rather than bypass the check. Operators must
still verify the physical BMC behind each route before enrollment.

Before sending a BMC request, the exporter synchronously persists its binding,
input digest, revision and `InFlight` state. It records completion after reading
the bounded response body. HTTP 401/403 becomes `Denied`; transport or incomplete
body execution becomes `Unknown`. Both states, and an interrupted `InFlight`,
block discovery and scrapes for 10 minutes, across restarts and configuration
changes. The store then admits one request. A BMC that answers it is `Allowed`
again, and any other outcome blocks the device for another 10 minutes. So a BMC
meets at most one refused login per 10 minutes from this exporter, and a BMC that
restarts does not stay blocked until someone steps in.
A block an operator enrolled carries no time and never ends by itself.
Missing state or an unenrolled UUID is not permission. Concurrent requests for
one device are rejected; another enrolled device can continue. A request already
cancelled before admission has no effects and does not poison an allowed record.
Fresh BMC connections prevent implicit reused-connection GET retries.

## Required configuration (not rollout instructions)

All files below are operator-managed protected files outside Git. UUIDs and
hostnames in these examples are synthetic. Existing exporter configurations
must be migrated explicitly; there is no implicit enrollment on startup.

The source configuration requires durable state, `spki_sha256`, and a `physical_uuid` on every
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
    "bmc_origin": "https://bmc.example.invalid:10443",
    "spki_sha256": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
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

An origin has no path, trailing slash, user information, query, or fragment and
uses a lowercase hostname with the exact configured port. Pins are 64 lowercase
hex characters. Raw/qualified targets always require the enrolled pin; an optional
CA file adds chain/hostname validation rather than replacing the pin. Do not
fetch new pins from an untrusted BMC during enrollment.

The store records when it blocked a device in `blocked_at`. An exporter from
before that field refuses to open such a store, so rolling back needs the block to
have ended first. A version 2 block written without the field never ends by itself.

The bound store format is version 2. Version 1 snapshots without origin/pin
bindings are rejected, not automatically upgraded or reinitialized. An existing
store must be retained and requires a separately reviewed state-preserving
migration; deleting it is not a migration. No live version 1 migration is
implemented by this change.

## Operator delivery, drain, and rollback

These are required operating constraints, not a deployed or approved rollout.
The deployment owner must approve durable single-writer storage and initial
enrollment before starting the exporter. Preserve every Denied/Unknown record;
inventory registration or credential rotation does not authorize Allowed state.
Keep the manager's executor client key out of the Collector and exporter.

The manager owns paired source/Collector desired outputs. Capture matching
revision annotations and stable resource versions, reject mixed pairs, and
install through the existing secret/deployment owners. Retain protected payloads
outside Git; do not race a secret reconciler or substitute static assignments.

For cutover, withdraw blocked targets and downstream scrape selection through
their owners, pause discovery and scrapes, stop the old exporter, and verify its
termination. Do not restart an old blocked-target source generation. Start a
reviewed baseline with scrapes paused, enable discovery only for approved scope,
then capture and install the manager-generated output pair. Before replacing an
exporter, drain requests and verify no InFlight ambiguity; retain the same store.
Resume collection only after confirming matching inputs and old-pod absence.

Verify actual image digests, admission persistence, client-key custody, blocked
target exclusion, advancing samples, and project-query authorization. Do not
test negative authentication against a real BMC. Any denial, uncertainty, missing
state, or ambiguous termination stops the rollout. Rollback means stop collection
and telemetry reconciliation while retaining admission history, not restore an
old source generation or admission snapshot. Local storage failure does not
authorize failover to a fresh store or pruning protected enrollment/state.

## Validation and deferred work

[Issue #314](https://github.com/datum-cloud/fleet/issues/314) tracks bounded
exporter request lifetime and controller blocked-status/backoff. These follow-ups
must preserve the 10 minute block and an operator's enrolled block; they do not
authorize resets.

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
