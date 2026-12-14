# Read-only sensor discovery

The Fleet manager uses `DiscoverUsing` with the authenticated exporter executor,
not direct BMC HTTP. The manager still owns traversal, parsing and mappings;
every actual request passes through the exporter's durable admission gate,
shared with scrapes. A missing executor fails closed. `Discover` is the direct
HTTP path used by synthetic tests. See the
[exporter's admission contract](../../docs/enhancements/hardware-telemetry/exporter.md#admission-and-durable-blocks).

`Discover` produces a trusted hardware qualification Assignment and a new Ledger;
it performs no ownership transition, publication, configuration write, or expiry.
The controller supplies explicitly approved read-only credentials and an independently
verified SHA-256 SPKI pin (64 hexadecimal characters). No credentials are inferred.
Only HTTPS GET is used, with TLS 1.2 minimum, leaf certificate validity checks,
pin verification during the handshake before HTTP Authorization transmission,
no redirects or proxies, 2 MiB per response, 128 requests, and a 45-second deadline
(shortened by the caller's context). Errors are fixed strings, never remote bodies,
URLs, or credential-bearing transport errors. A pin is the trust anchor; Web PKI
chain and hostname verification are intentionally replaced, not silently relaxed.

HTTP 401 and 403 responses at any request stage stop the current call immediately
without retries and return the fixed, sanitized `ErrAuthenticationDenied` error.
`errors.Is(err, ErrAuthenticationDenied)` identifies either response, while
`errors.Is(err, ErrDiscovery)` remains true for every discovery failure, including
denials. Other failures retain the generic `ErrDiscovery` error. Neither error
contains response bodies, headers, URLs, credentials, or raw transport errors.
Failures return an empty Assignment and the unchanged input Ledger, including
denials during pagination or the final System identity check.

This package only classifies the error; it keeps no state between calls. The
block is durable in the exporter: when a request through the executor gets a
401 or 403, the exporter records that server as Denied in its admission store.
Every later discovery and scrape for that server is then refused, across
exporter and manager restarts, until an operator acts. A transport failure or
an incomplete response is recorded as Unknown and blocks the same way. Calling
`Discover` directly, as tests do, bypasses that store.

## Supported shape

The implementation follows the pinned exporter at
`third_party/idrac_exporter/REVISION` and its qualified collector overlay:

- Root Systems and Chassis collections, at most 16 pages and 1024 members each;
  pages require Members, reject duplicate members/cycles, and verify supplied counts.
- Exactly one System (the qualified exporter rejects multiple Systems), whose UUID
  equals the Device's canonical lowercase UUID after only ASCII case normalization.
  The System UUID is checked again after discovery. PhysicalID is that UUID.
- Exactly one System-to-Chassis link and one reciprocal ComputerSystems link. The
  selected Chassis must occur in the root Chassis collection.
- Legacy Chassis Thermal only, with at most 1024 combined fan/temperature tuples,
  no paginated sensor arrays, and exact supplied array counts. No ThermalSubsystem,
  unified Sensors, OEM, or inferred topology support.
- Fans require MemberId, exporter-effective name (`FanName` before `Name`), and
  units (`ReadingUnits` before `Units`, `RPM` normalized to `rpm`). Temperatures
  require MemberId and Name; units are celsius and raw PhysicalContext is retained.
  Unsupported units, duplicate family/MemberId pairs, malformed readings, or labels
  the Collector compiler cannot safely represent reject the entire discovery.
- Missing/null readings and absent/disabled sensors remain mapped. No readings or
  health claims are returned, and no values are synthesized. Missing MemberId is
  never replaced with an array index.
- Links may be same-origin absolute or relative Redfish URLs. Query strings,
  fragments, percent encoding, traversal segments, foreign origins, and noncanonical
  paths are rejected. Selected resource paths must pass Assignment.Validate.

## Durable identity contract

Callers retain one Ledger per declared identity lifetime, across restarts, target
changes, and sensor disappearance. The controller scopes that lifetime by authority,
Project UID, and Device UID; it does not migrate a ledger between Projects. A caller
that promises cross-Project component continuity must explicitly transfer the ledger
as part of its ownership transition. Callers must serialize
discovery/commit for that identity and durably persist the returned ledger **before**
publishing or activating the Assignment. Discovery does not provide that transaction.
An empty ledger is appropriate only for a genuinely new identity, not recovery from
missing/corrupt state. Never discard tombstones or reset a ledger to bypass exhaustion.

Entries keys are canonical JSON arrays `[family, id, name, units, context]`, with
exact exporter-effective identity strings. Each family allocates consecutive IDs
from zero through 4095, irrespective of numeric MemberId. Sorting by family and
MemberId makes initial allocation deterministic; array positions and hashes never
assign IDs. Changed tuples consume new IDs, unchanged reappearing tuples recover
their original IDs, and disappeared tuples remain reserved. An indistinguishable
replacement with the identical tuple cannot be detected by this protocol.

Next stores each family's next never-used ID (4096 means exhausted). Ledger
validation requires canonical valid keys, unique family/component reservations,
all entries below Next, and contiguous reservation coverage. A failed call returns
the original ledger and an empty Assignment; input maps are never mutated. Successful
calls return independent maps. Entirely empty discovery fails rather than fabricating
a sensor or producing an invalid empty Assignment.

Synthetic tests: `go test -race ./internal/hardwaretelemetrydiscovery`.
No tests contact real BMCs or use production credentials.
