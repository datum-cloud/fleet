# Known exporter gaps

[Hardware telemetry proposal](README.md)

Behavior of the upstream `idrac_exporter` v3.1.0 that some Redfish
implementations expose. Fix or qualify each one on the target hardware before
tenant release.

- **Missing temperature readings become zero.** Some sensors report
  `State: Enabled` without `ReadingCelsius`, and the exporter emits `0`. Keep
  absent readings absent.
- **Missing power values become zero.** A `PowerControl` entry can omit
  `PowerConsumedWatts` and `PowerCapacityWatts` while supplying
  `PowerMetrics`, and `PowerSupplies` can be absent. Do not publish zero
  consumption or capacity.
- **Power readings without units.** `Sensors` entries can report a power
  reading with no `ReadingUnits`. Do not publish these as watts because of
  their names.
- **Pagination.** The `Sensors` collection can be paginated. An alternative
  collector must follow the next link.
- **The preferred endpoint.** The exporter prefers the legacy `Power` resource
  whenever it exists, even when `PowerSubsystem` is also advertised. Preferring
  the latter alone does not guarantee PSU coverage.
- **A clean scrape is not coverage.** The error counter can stay zero while
  metrics are missing or false.
- **Labels need filtering.** Machine, memory and drive series carry serial
  numbers, hostname and SKU. Do not expose raw series to tenants.
- **Inventory entries.** Drive series can include USB devices. Do not equate
  the series count with the number of data disks.
