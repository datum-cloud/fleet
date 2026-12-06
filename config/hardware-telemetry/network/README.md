# Network device telemetry

The [collector template](collector.json.template) renders a configuration fragment
for one reviewed Device. From the Fleet checkout, run
`python3 config/hardware-telemetry/network/render.py assignment.json`.

## What it collects

Every 60 seconds the collector reads the Device over SNMPv3 and publishes the
received and transmitted byte counters of every interface the Device reports.
Nothing is filtered, and there is no per-port configuration. Each counter is
labelled with the interface name the Device reports.

## Identity sample

Each scrape also publishes one `fleet_network_device_info` sample. It has the
value 1 and the label `device_uid`. It comes from one per-Device reading, not
from a port counter. The receiver gives every sample of a scrape the same
timestamp, so the identity sample and the counters of that scrape always match.
Readers should trust a counter only when an identity sample with value 1 exists
at exactly its timestamp.

## Labels

| Series | Labels |
| --- | --- |
| `fleet_network_receive_bytes_total`, `fleet_network_transmit_bytes_total` | `interface`, `site`, `device`, `resource_namespace`, `resource_name` |
| `fleet_network_device_info` | `device_uid`, `site`, `device`, `resource_namespace`, `resource_name` |

There are no other labels.

## Inputs

Infrastructure supplies these non-secret assignment values: `DEVICE`,
`ENDPOINT`, `USERNAME`, `DEVICE_UID`, `SITE`, `NAMESPACE`, `RESOURCE_NAME`, and
`REMOTE_WRITE`. The assignment must contain exactly these keys. Infrastructure
also supplies the VPN endpoint and secret references for `PORT_AUTH` and
`PORT_PRIV`. Merge the result into the existing collector without replacing
other pipelines.

## Mapping to Fleet components

Mapping an interface name to a Fleet component happens when the data is read.
It is not part of this configuration.

## Status

This template is proposed and was tested locally against a synthetic SNMP agent.
It is not proof of live delivery.
