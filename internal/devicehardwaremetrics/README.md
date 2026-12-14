# Inventory-owner Device hardware projection

`ProjectReadings(now, policy, snapshot, readings)` is a pure function that
turns qualified readings into series for the Device's inventory-owning Project.
It has no network, Kubernetes or Prometheus code. The
[device hardware publisher](../devicehardwarepublisher/README.md) is its only
runtime caller.

## Output

Two families, `datum_fleet_device_hardware_fan_speed_rpm` and
`datum_fleet_device_hardware_temperature_celsius`, with exactly seven labels:
`resourcemanager_datumapis_com_project_name`, `project_uid`,
`project_authority`, `device`, `device_uid`, `component` and
`visibility="inventory_owner"`. Each series keeps the original sample
timestamp. No incoming label is copied. Allocation and custody do not change
the result.

## Rules

- A binding needs fresh, revision-bearing observations of the Device, the
  Project and the physical mapping. Age limits are strict: a value at its
  maximum age is expired; future and zero times fail.
- Missing or deleting identities, conflicting authority, duplicate Devices or
  targets, ambiguous routes, duplicate sensors and duplicate readings reject the
  whole batch.
- Missing and non-finite values and negative RPM are omitted. Zero and
  negative Celsius are valid.
- Components are explicit stable numbers from the qualified mapping, never scrape
  order or a hash, and are not reused for a replacement sensor.

`hardwareotelconfig.Compile` in
[`internal/hardwareotelconfig`](../hardwareotelconfig/config.go) compiles the same
snapshot into a Collector receiver for the exporter's raw route. Nothing in the
manager calls it. The manager's renderer uses `CompileAssignmentMTLS` for the
qualified route.

```sh
go test -race ./internal/devicehardwaremetrics ./internal/hardwareotelconfig
```
