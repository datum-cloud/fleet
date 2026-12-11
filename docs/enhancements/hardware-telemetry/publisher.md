---
status: implementable
stage: alpha
---

# Device hardware publisher

[BMC hardware telemetry](README.md) · [Architecture](architecture.md)

- [Summary](#summary)
- [What it does](#what-it-does)
- [Known gap: two writers](#known-gap-two-writers)
- [Status](#status)

## Summary

The Device hardware publisher is a separate, optional service that re-exposes
qualified fan speed and temperature readings, already stored in an operator
metrics store, as the same two families the shared Collector writes. It
attributes each reading to the Project that owns the Device in inventory.
Fleet's manager, exporter and Collector do not depend on it.

## What it does

- Reads the current Project and Device from inventory, with read-only access to
  those named objects.
- Reads stored source samples for each configured Device and checks that the
  scrape was successful and that its diagnostics carry the same stored
  timestamp as the sample.
- Publishes the two families with the same seven labels and original
  timestamps as the [architecture](architecture.md#metrics-and-presentation)
  defines. Missing readings stay missing.
- Fails closed: on any authority, source or configuration error it returns no
  metrics, and it never backfills samples from before its current session.

Which source samples belong to which Device is an operator-qualified mapping,
with a retained evidence record. The publisher checks its structure and the
live inventory binding. It cannot validate the evidence itself.
[Code-level detail](../../../internal/devicehardwarepublisher/README.md) covers
configuration, source queries and rollout.

## Known gap: two writers

The publisher and the Collector's rename path both emit
`datum_fleet_device_hardware_fan_speed_rpm` and
`datum_fleet_device_hardware_temperature_celsius`. The design wants one writer
for a family. Which path stays has not been decided, and the
[architecture](architecture.md#metrics-and-presentation) describes the
Collector path as the one Fleet configures. Running both against the same store
would produce duplicate series, so a deployment must enable only one.

## Status

| Component | Status |
| --- | --- |
| Publisher service and projection library | Implemented; synthetic tests |
| Image | Published by its own workflow |
| Deployment, qualified source mapping, Project queries | Not deployed or verified live |
