---
status: provisional
stage: alpha
---

# Consumer hardware metric projection

[BMC hardware telemetry](README.md) · [Architecture](architecture.md)

This is a proposal. Fleet has a tested projection library for it, but nothing
calls the library and no consumer receives these metrics.

- [Summary](#summary)
- [Motivation](#motivation)
- [Proposal](#proposal)
- [Design details](#design-details)
  - [Eligibility](#eligibility)
  - [Output contract](#output-contract)
  - [Required changes](#required-changes)
  - [Delivery and authorization](#delivery-and-authorization)
- [Production readiness review questionnaire](#production-readiness-review-questionnaire)
- [Implementation history](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)

## Summary

A Metal consumer that holds a server would see that server's fan speed and
temperature in its own Project while it holds the server, under the consumer's
identity rather than the inventory owner's.

## Motivation

The [inventory-owner view](architecture.md) serves the Project that owns the
hardware. A consumer renting a server from a provider has no access to the
provider's Project but still needs to know when its server runs hot or loses a
fan.

## Proposal

Project each hardware reading to the consumer whose active allocation holds the
server, only between verified activation and the start of release. Unknown,
stale, or conflicting ownership produces nothing. The inventory-owner view is
unchanged, so one server can have both an owner series and a consumer series,
each under its own identity.

## Design details

### Eligibility

A reading reaches a consumer only when all of these hold at the time of the
reading:

- The allocation has a verified activation time, set once by the coordinator
  after the first successful installation and activation gate, or after a
  verified network and power handoff for an allocate-only machine.
- The device's custody holder is that allocation, and the asset is not
  releasing, cleaned, or released.
- The consumer Machine is not deleting or releasing.
- The reading is at least one scrape interval after activation and is fresh.
- The current consumer Project authority and UID match the allocation.

Reallocation never relabels an earlier reading, and history stays with the
consumer that received it.

### Output contract

| Exporter family | Output family | Unit |
| --- | --- | --- |
| `idrac_sensors_fan_speed` | `datum_metal_hardware_fan_speed_rpm` | RPM |
| `idrac_sensors_temperature` | `datum_metal_hardware_temperature_celsius` | Celsius |

Labels are the Project routing name, Project UID and authority, allocation UID,
Machine UID, namespace, Machine name, and component. No incoming label is
copied. Namespace and Machine must name consumer-visible records, never
provider inventory. Missing and non-finite readings and negative fan speeds are
absent; zero is valid. Samples keep their source timestamps. The names are
provisional.

### Required changes

- A write-once activation time on the coordinator's allocation record. No
  existing field records successful activation: allocation commitment, a
  successful operation, and projected Ready status do not.
- An authenticated reader that resolves the current custody binding, the
  capacity-to-Device mapping, and the consumer Project identity, and rechecks
  them after collection.
- A publisher that applies the projection with original timestamps and writes
  the consumer families. Unlike the inventory-owner families, which currently
  have [two writers](publisher.md#known-gap-two-writers), these need exactly one.

### Delivery and authorization

- Raw exporter families and diagnostics never reach consumer federation.
- Federation allows exactly the two consumer families and their labels.
- Queries and exports are scoped by Project name. A reused name could read an
  earlier Project's history, so delivery needs route-name non-reuse for the
  retention period or UID enforcement in queries and exports.
- Tests must cover authority outages, release and reallocation during a scrape,
  Project recreation, and two Projects through the real query and export path.

## Production readiness review questionnaire

**How is it enabled?** It cannot be yet. The activation time, reader, and
publisher do not exist.

**What has been verified?** Synthetic tests of the projection rules only.

## Implementation history

- 2026-11-29: Projection library and its synthetic tests.

## Drawbacks

It adds a second attribution path, with its own authority reads and release
race to bound.

## Alternatives

- **Recording rule joining hardware series to an allocation info series.** Keeps
  the join in the metrics store, but a missing or stale info series must fail
  closed, and the join cannot recheck custody after collection.
- **Grant consumers read access to the owner's series.** Exposes the owner's
  identity and history across allocations.
