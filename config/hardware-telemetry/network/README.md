# Network port telemetry

The [collector template](collector.json.template) renders a configuration fragment
for one reviewed Device and port. From the Fleet checkout, run
`python3 config/hardware-telemetry/network/render.py assignment.json`.
Infrastructure supplies non-secret assignment values, the VPN endpoint,
remote-write destination, and secret references for `PORT_AUTH` and `PORT_PRIV`.
Merge the result into the existing collector without replacing other pipelines.
