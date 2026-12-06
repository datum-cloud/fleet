# Network device telemetry

The [collector template](collector.json.template) renders a configuration fragment
for one reviewed Device. From the Fleet checkout, run
`python3 config/hardware-telemetry/network/render.py assignment.json`.

## What it collects

Every 60 seconds the collector reads the Device over SNMPv3 and publishes the
received and transmitted byte counters of every interface the Device reports.
Nothing is filtered, and there is no per-port configuration. Each counter is
labelled with the interface name the Device reports.

## Labels

Both series, `fleet_network_receive_bytes_total` and
`fleet_network_transmit_bytes_total`, carry `interface`, `site`, `device`,
`resource_namespace` and `resource_name`. There are no other labels and no
other series.

## Inputs

Infrastructure supplies these non-secret assignment values: `DEVICE`,
`ENDPOINT`, `USERNAME`, `SITE`, `NAMESPACE`, `RESOURCE_NAME`, and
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
