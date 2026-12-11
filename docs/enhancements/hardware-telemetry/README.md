---
status: implementable
stage: alpha
---

# BMC hardware telemetry

[Documentation overview](../../README.md) · [Architecture guide](../../architecture/README.md)

- [Summary](#summary)
- [Motivation](#motivation)
- [Proposal](#proposal)
  - [User stories](#user-stories)
  - [What Projects get](#what-projects-get)
  - [Status](#status)
  - [Documents](#documents)
- [Design details](#design-details)
  - [Telemetry ownership boundary](#telemetry-ownership-boundary)
  - [Security](#security)
  - [Failure behavior](#failure-behavior)
  - [Proposed: allocation-scoped consumer view](#proposed-allocation-scoped-consumer-view)
- [Production readiness review questionnaire](#production-readiness-review-questionnaire)
- [Implementation history](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)

## Summary

Fleet collects fan speed and temperature from each server's management
controller (BMC) and publishes them to the Project that owns the server in
inventory. Collection runs through one shared exporter and OpenTelemetry
Collector per site. The Fleet manager keeps their configuration in step with
registered Devices, and the Platform Telemetry Service stores and serves the
data.

## Motivation

Server owners cannot see their hardware's health, and the management network
that reports it is private by design. Operators learn about a failing fan from
an outage instead of a reading. Both need hardware readings in the metrics
system they already use, without access to BMCs or BMC credentials.

### Goals

- Publish hardware readings for every registered, credentialed Device to its
  inventory-owning Project.
- Never change a server, a Fleet record, or a Device's availability by reading
  it.
- Use the platform's existing metrics store, query API, and export policy.

### Non-goals

- Data from inside a server's operating system.
- Creating or rotating BMC accounts. Read-only credentials come from the
  credential owner.
- Power, PSU, inventory, and firmware data, until each is qualified.
- Prebuilt dashboards and alert rules.

## Proposal

### User stories

- **Owner sees hardware health.** A Project that owns `server-a` charts its fan
  speeds and temperatures alongside its other metrics.
- **Owner exports metrics.** The Project sends those metrics to its own
  monitoring stack with the platform's export policy.
- **Operator adds a server.** Registering a supported Device with approved
  credentials starts collection without editing scrape jobs.
- **Operator retires a server.** Collection stops; history stays.
- **Gaps are gaps.** When a reading is unavailable, the series is missing, never
  zero or a cached value.

### What Projects get

Two families, `datum_fleet_device_hardware_fan_speed_rpm` and
`datum_fleet_device_hardware_temperature_celsius`, with seven labels: the
Project routing name, Project UID and authority, Device name and UID, a stable
sensor component number, and `visibility="inventory_owner"`. Readings keep
their source timestamps. No address, serial, or raw BMC label is published.
The [architecture](architecture.md#metrics-and-presentation) defines the
contract.

### Status

| Component | Status |
| --- | --- |
| Hardware exporter: a local Fleet overlay on the upstream `idrac_exporter`, built from a pinned upstream commit | Implemented; synthetic tests; image published |
| Durable BMC admission in the exporter | Implemented; synthetic tests |
| Fleet manager reconciliation: periodic inventory reads, sensor discovery, exporter and Collector configuration | Implemented; synthetic tests; off unless configured; polls instead of watching, see [known gaps](#known-gaps) |
| [Device hardware publisher](publisher.md): re-exposes stored qualified readings | Implemented; synthetic tests; image published; not deployed; overlaps the Collector's writes, see [known gaps](#known-gaps) |
| Collector attribution and filtering | Implemented as generated configuration; checked against the stock Collector locally |
| Exporter deployment template | Packaged with zero replicas; lacks the admission store, qualified and executor listeners, and TLS Secrets the current exporter needs |
| Resource metadata policies for dashboards | Packaged as an optional component |
| Delivery to Platform Telemetry and Project queries | Not verified live |
| Allocation-scoped consumer view | [Proposed](#proposed-allocation-scoped-consumer-view); projection library only |

### Documents

| Document | Covers |
| --- | --- |
| [Architecture](architecture.md) | Shared pipeline, ownership, reconciliation, metrics contract |
| [Hardware exporter](exporter.md) | Overlay changes, listeners, trusted assignments, admission, BMC trust |
| [Device hardware publisher](publisher.md) | The optional service that re-exposes stored readings; the dual-writer gap |
| [Resource metadata](resource-metadata.md) | Device metadata policies for dashboards |
| [Consumer projection](consumer-integration.md) | Proposed allocation-scoped consumer view |

## Design details

### Telemetry ownership boundary

- **Fleet** owns read-only collection, physical-to-Device binding,
  inventory-owner attribution, stable sensor identity, and the two published
  families. The [architecture](architecture.md) describes how.
- **Resource metadata** is a separate, optional feed: Fleet-owned policies that
  `resource-metrics` evaluates against Device objects. It supplies display
  labels, not readings, and neither feed depends on the other. See
  [resource metadata](resource-metadata.md).
- **Platform Telemetry** owns ingestion, storage, and customer query and export
  authorization. A Project label names the owner; it never grants access.

Sensor readings never go into Kubernetes status. Allocation and custody do not
change which Project receives a Device's readings.

### Security

- **Credentials.** BMC credentials exist only in protected Secrets and the
  exporter's configuration. They never appear in labels, records, metrics,
  logs, Git, or the Collector's configuration.
- **BMC trust.** Every target requires a pinned key. The exporter checks the
  pin before it sends credentials, and there is no option to skip verification.
  [fleet#234][pin-issue] remains open to contribute the pin to the upstream
  exporter. See [BMC trust](exporter.md#bmc-trust).
- **Refused credentials.** A 401 or 403 from a BMC is recorded durably and
  blocks all further requests to that server, across restarts, until an
  operator acts. See [admission](exporter.md#admission-and-durable-blocks).
- **Callers.** The Collector and the Fleet manager reach the exporter only over
  mutual TLS with distinct client identities. Raw diagnostics stay on the
  operator network.

### Known gaps

- **Two writers.** The Collector's rename path and the
  [publisher](publisher.md) both emit
  `datum_fleet_device_hardware_{fan_speed_rpm,temperature_celsius}`. The design
  wants one writer, and which stays is undecided.
- **Polling reconciler.** The manager's telemetry reconciler requeues on a timer
  and lists inventory each pass. It does not watch Devices, Secrets, or state
  records, which departs from the project's controller-runtime direction.
- **Deployment template.** The packaged template does not yet carry what the
  current exporter needs. See the
  [template README](../../../config/hardware-telemetry/README.md).

### Failure behavior

| Condition | Result |
| --- | --- |
| BMC unreachable or a required read fails | No readings for that scrape; collection failure is reported to operators. |
| Field missing from a BMC response | The series is absent, not zero. |
| BMC refuses the credential | The server is blocked until an operator acts. |
| Inventory read fails | The manager keeps the current configuration and retries on its next pass. A failed read is never an empty inventory. |
| Exporter or Collector down | Series go stale for the site. |

### Proposed: allocation-scoped consumer view

This section is a proposal. Nothing in it is deployed.

A Metal consumer that holds a server could also see that server's readings,
under its own identity, only while it holds the server. That view would join
hardware series to the active allocation, start after handover, stop when
release begins, and publish nothing when ownership is unknown. It needs an
authoritative activation time on the allocation record and a fenced reader,
neither of which exists. A pure projection library and its contract are in the
[consumer projection](consumer-integration.md) document; nothing calls it yet.
The inventory-owner view above does not depend on it.

## Production readiness review questionnaire

### How do operators enable or disable the feature?

Enable it per site by starting the Fleet manager with a hardware telemetry
configuration and running the exporter and Collector with the outputs it
writes. Disable it by removing that configuration and applying the baseline
without generated targets.

### Does enabling the feature change any default behavior?

No. Allocation, custody, and inventory behavior are unchanged.

### What must operators monitor?

Discovery failures, collection success and coverage per target, blocked
servers in the exporter's admission store, Collector export failures, and stale
readings.

### What does the feature depend on?

Fleet inventory, read-only BMC credentials and pins, the shared exporter and
Collector, and Platform Telemetry's ingestion, query, and export paths.

### Does the feature add API types or calls?

No API types. On each pass the manager lists Devices in its configured scope and
reads and writes Secrets and ConfigMaps in one telemetry namespace.

## Implementation history

- 2026-11-27: Proposed, with the upstream exporter selected.
- 2026-11-29: Gated exporter collection.
- 2026-12-01: Inventory-owner attribution in a shared Collector.
- 2026-12-02: Durable BMC admission.
- 2026-12-10: Documentation corrected to match the code: the reconciler polls,
  and the publisher still exists beside the Collector path.

## Drawbacks

- Fleet carries a local overlay on an exporter it does not control.
- A configuration change restarts the shared exporter and interrupts every
  target at the site.
- Queries and exports are scoped by Project name, so a reused Project name can
  read an earlier Project's history.

## Alternatives

| Alternative | Why not |
| --- | --- |
| Write a Fleet exporter on a Redfish library | Duplicates a maintained project. |
| Telegraf Redfish input | Covers only power and thermal, with a heavy dependency tree. |
| `ipmi_exporter` | Needs remote IPMI, which is not assumed reachable. |
| `redfish_exporter` | Unmaintained. |
| A separate publisher that re-exposes stored samples | It exists as an optional service, but writes the same families as the Collector, so only one may run. Which path stays is undecided. |

[pin-issue]: https://github.com/datum-cloud/fleet/issues/234
