---
status: implementable
stage: alpha
---

# Hardware exporter

[BMC hardware telemetry](README.md) · [Architecture](architecture.md)

- [Summary](#summary)
- [Motivation](#motivation)
- [Proposal](#proposal)
- [Design details](#design-details)
  - [Upstream base and local changes](#upstream-base-and-local-changes)
  - [Listeners](#listeners)
  - [Trusted assignments](#trusted-assignments)
  - [Admission and durable blocks](#admission-and-durable-blocks)
  - [BMC trust](#bmc-trust)
  - [Configuration changes](#configuration-changes)
- [Production readiness review questionnaire](#production-readiness-review-questionnaire)
- [Implementation history](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)

## Summary

One exporter process per site reads server BMCs over Redfish. It is the
upstream `idrac_exporter` with a local Fleet overlay, built from a pinned
upstream commit. The overlay is not an upstream contribution. Every BMC request,
whether a scrape or the Fleet manager's sensor discovery, goes through this
process and its durable admission record for that server.

## Motivation

The upstream exporter reports missing readings as zero, can fall back to cached
power values, counts a partial read as a successful scrape, and retries failed
logins on every scrape. Each of these would show a false value to a Project or
lock out a BMC account. Fleet needs an exporter that reports absence as absence,
reads only what it was told to read, and never retries a refused credential.

## Proposal

Keep the upstream Redfish models, metric descriptors, and emission code. Add a
separate entry point that:

- reads one exactly configured target per scrape, with GET requests only;
- publishes fan speed and temperature for Fleet attribution only through an
  authenticated listener, bound to a trusted assignment;
- executes the manager's discovery requests through the same per-server gate;
- persists a refused login or an uncertain request, and blocks that server until
  an operator acts.

## Design details

### Upstream base and local changes

The overlay is added to the pinned upstream tree at build time. It changes no
upstream file. The changes relative to upstream are:

| Upstream behavior | Overlay behavior |
| --- | --- |
| A missing temperature or power value reads as `0`. | A missing value is absent. A real zero stays zero. |
| Power can fall back to a cached last value. | No cached values. Power and PSU families are not exposed. |
| A failure in one section still returns a successful scrape. | Any failed required read returns no hardware metrics and reports collection failure. |
| A clean scrape implies full coverage. | A separate coverage signal is `0` when any returned sensor has no usable reading. |
| Machine, memory and drive series carry serials, hostnames, and SKUs. | Only system health, fan health, fan speed, and temperature are exposed. |
| Failed authentication falls back and retries on every scrape. | A refused login is recorded and blocks the server. See [admission](#admission-and-durable-blocks). |
| TLS verification can be skipped. | Every target requires a key pin. See [BMC trust](#bmc-trust). |
| Configuration can be reloaded. | Configuration is fixed until restart. |

Only legacy Thermal data on single-system BMCs is supported. Paginated sensor
arrays, unified Sensors, and multi-system BMCs fail closed instead of being
guessed.

### Listeners

| Listener | Caller | Serves |
| --- | --- | --- |
| Raw HTTP, port 9348 | Operator scraper | Process health and raw operator diagnostics for one configured target |
| Qualified HTTPS, port 9349 | OpenTelemetry Collector | Fan speed and temperature samples for one trusted assignment |
| Executor HTTPS, port 9350 | Fleet manager | Bounded Redfish GET requests for sensor discovery |

The packaged template exposes only port 9348 today; the
[template README](../../../config/hardware-telemetry/README.md#what-an-operator-must-add)
lists what an operator adds for the others. Both HTTPS listeners require TLS 1.2 or newer and a client certificate from a
configured CA whose single URI SAN equals the configured identity. The Collector
and the manager use different identities. The qualified route is never served on
the raw listener, and there is no plaintext fallback. Raw diagnostics stay on the
operator network and never reach a Project.

Raw and qualified scrapes of the same server share one gate. A second request
while one is running is refused, not queued, and a refused or cancelled request
never returns partial samples.

### Trusted assignments

An assignment is static configuration from the Fleet manager. It names the
Project and Device the target belongs to, the BMC's system UUID and the exact
System, Chassis, and Thermal resources, and each sensor's stable component
number. Its digest binds the exporter and Collector configuration to the same
version; a scrape for a different digest is refused. The digest is not a lease
or a credential.

The exporter trusts the assignment's ownership. It does not read inventory and
the assignment does not expire. Keeping ownership current, and removing a target
when a Device leaves scope, is the manager's job. A stale assignment keeps
labeling new readings with its configured owner until it is replaced.

For each qualified scrape, the exporter checks the BMC's system UUID against the
assignment before and after reading Thermal data, requires the sensor tuples to
match the assignment exactly, and rejects the whole batch on an unexpected or
duplicate sensor. Missing, disabled, null, negative-RPM, and non-finite readings
are absent. Each sample carries the time its Redfish response was decoded. That
is the observation time, not the BMC's measurement time. Samples older than the
configured maximum age, which must be between 1 and 600 seconds, are dropped.

The exporter publishes the raw sensor families only. The Collector renames
them, assigns components, and applies the Project and Device labels described
in the [architecture](architecture.md#metrics-and-presentation).

### Admission and durable blocks

The exporter keeps a durable admission record for each enrolled server, keyed
by its physical UUID. Enrollment binds the UUID to one BMC origin and one key
pin. Two servers cannot share an origin or a pin. A request whose origin or pin
does not match the enrollment makes no outbound call.

Before each BMC request the exporter records it as in flight. When the request
finishes, the record becomes:

| Outcome | Record | Effect |
| --- | --- | --- |
| Response read in full | Allowed | Later requests proceed. |
| HTTP 401 or 403 | Denied | All later discovery and scrapes for that server are refused. |
| Transport failure or incomplete body | Unknown | Same as Denied. |
| Process stops mid-request | In flight | Same as Denied. |

Denied, Unknown, and in-flight records survive restarts and configuration
changes. A restart never clears them. Neither a missing record nor an unenrolled
server is permission. Enrollment is an explicit offline step, and only an
operator can mark a server Allowed. There is no reset or re-enrollment command
yet. Never delete the admission store to clear a block.

The store needs durable storage with exactly one exporter writer. Locking covers
one host; separate volumes or remote exporters are not fenced against each
other.

### BMC trust

Every target requires a SHA-256 pin of the BMC certificate's public key. The
exporter checks the pin and the certificate's validity period during the TLS
handshake, before it sends any credential. An optional CA bundle adds chain and
hostname checks but never replaces the pin. There is no option to skip
verification, and no proxy is inherited from the environment.

Pins are recorded at enrollment from a trusted source, never fetched from the
BMC being enrolled. The overlay already enforces the pin. [fleet#234][pin-issue]
stays open to contribute the per-host pin to the upstream exporter, so that the
local change can be dropped.

### Configuration changes

Source configuration, assignments, the BMC CA, and listener certificates are
read once at startup. The exporter checks them before and after each qualified
scrape. Any change, removal, or unsafe permission closes the qualified listener
until restart, even if the original bytes return. Rotating credentials, pins, or
certificates, or removing a target, means replacing the files and restarting the
process.

## Production readiness review questionnaire

**How is it enabled?** The deployment owner runs the exporter with an
initialized admission store and the protected configuration the Fleet manager
supplies. The packaged template has zero replicas and does not yet mount the
admission store or expose the HTTPS listeners.

**What must operators monitor?** Collection success and coverage per target,
the collection start time, blocked servers in the admission store, and a closed
qualified listener.

**How is it rolled back?** Stop the exporter and keep its admission store.
Rolling back never means restoring an older store or deleting one.

**What has been verified?** Synthetic tests against local Redfish and TLS
servers, run with the race detector inside the pinned upstream module. No test
contacts a BMC.

## Implementation history

- 2026-11-27: Upstream exporter selected.
- 2026-11-29: Gated raw collection in a local overlay.
- 2026-11-30: Qualified listener with mutual TLS.
- 2026-12-01: Trusted assignments from the Fleet manager.
- 2026-12-02: Durable admission and the manager's discovery executor.
- 2026-12-03: Admission bound to each server's BMC origin and key pin.

## Drawbacks

- The overlay must be rebased when the upstream pin moves.
- Any configuration change needs a restart, which briefly interrupts every
  target on that exporter.
- A blocked server stays blocked until an operator acts.

## Alternatives

| Alternative | Why not |
| --- | --- |
| Fork upstream | Two codebases to maintain for a small set of changes. |
| Write a Fleet exporter | Duplicates the maintained Redfish models. |
| Contribute the changes upstream first | Still the goal for generic fixes, but Fleet cannot wait on upstream review for safety behavior. |
| Let the manager call BMCs directly | Discovery and scrapes would not share one durable block, so a refused credential could be retried. |

[pin-issue]: https://github.com/datum-cloud/fleet/issues/234
