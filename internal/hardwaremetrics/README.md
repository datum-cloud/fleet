# Consumer hardware metric projection library

This package implements the projection rules of the proposed
[consumer projection](../../docs/enhancements/hardware-telemetry/consumer-integration.md).
Nothing in Fleet calls it yet.

`ProjectReadings(now, policy, authority, readings)` is a pure function over
immutable caller-owned inputs. It has no network, Kubernetes, or Prometheus
code. The caller supplies a complete, revision-identified `AuthoritySnapshot`
with one `Binding` per device: distinct device, capacity, allocation, and
Machine UIDs, the consumer Project lifetime, the custody holder, explicit
active and non-releasing state, and the coordinator activation time. A
populated struct is not proof of authority; only a trusted adapter may build
one.

The function returns `datum_metal_hardware_fan_speed_rpm` and
`datum_metal_hardware_temperature_celsius` series with the source timestamp
kept. It rejects stale, future, missing, or ambiguous authority, readings
before activation plus one scrape interval, duplicate reading identities, and
unsupported families. It copies no incoming label.

```sh
go test -race ./internal/hardwaremetrics
```
