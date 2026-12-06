# Network port telemetry

The [collector template](collector.json.template) renders a configuration fragment
for one reviewed Device and port. From the Fleet checkout, run
`python3 config/hardware-telemetry/network/render.py assignment.json`.
Infrastructure supplies non-secret assignment values, the VPN endpoint,
remote-write destination, and secret references for `PORT_AUTH` and `PORT_PRIV`.
Merge the result into the existing collector without replacing other pipelines.

## API-driven replacement plan (library only)

On a Device, set `spec.networkTelemetryPorts: [left, right]` to request those
IDs from its own `spec.components`; omit or clear the list to request none.
Neither a template, a display name, a cable nor a NetworkPort alone opts in.
There is no new status writer. A staff member requesting ports cannot specify
endpoints, credentials, ifIndexes, labels or mapping evidence through this field.

The [planner](../../../internal/networktelemetry/plan.go) intersects explicit
intent with a complete, separately approved mapping snapshot. The target owner
must bind the snapshot to the serving inventory authority, namespace, name,
Device UID and an immutable target revision. A revision identifies one gateway
route, credential binding, hardware identity and immutable mapping snapshot.
Issue a new target revision for every mapping change, including an ifIndex-only
change, even when the old approval has not expired. Before applying a plan,
compare both its target revision and its observed Device resourceVersion for
equality with the current inputs; never order opaque resource versions. Use current reviewed IF-MIB
evidence, with a verification time and expiry. A known reboot, renumbering,
rebind or loss of confidence invalidates approval immediately; do not wait for
expiry. Never query an unapproved target to fill a mapping. Ambiguous records
suppress the target. No Device field can create or renew approval.

The [named reader](../../../internal/networktelemetry/read.go) is driven by
the target owner's authorized scopes, not a Device list. Each result is a full
replacement *for that exact scope*, including an empty replacement on failure.
Removing a port removes both its assignment and its two exact federation
matches; the last port also removes Device info. These are desired outputs,
not evidence of withdrawal or a running collector.

### Remaining staging integration (not installed)

In `datum-cloud/infra`, under `apps/fleet-system/hardware-telemetry/`:

- Follow `publisher/staging/root-rbac/iam-role.yaml` and its UID-bound policy
  binding for named Device GETs; do not borrow the publisher identity.
- Replace the static `otel/staging/runtime/network-assignment.json` input and
  network section of `network-pipeline.yaml` with a single writer consuming
  replacement plans. `network-port.yaml` still owns the authorized forward,
  secret references and network policy. Resolve only approved target revisions.
  Serialize per scope, recheck input versions before applying, fence delayed
  writers, arm a local expiration deadline, and stop old scopes on revocation
  or restart before enabling replacements. No stale last-good fallback.
- Produce one Device info series per verified sample timestamp and attach the
  plan's UID to counters as well. Replace `otel/staging/federation/network-port.yaml`'s
  legacy UID-less counter match: use the exact `StaffMatches` tuples for both
  query and keep rules (escape literals for each syntax), preserve labelkeep,
  and never combine independent lists. Gate federation until collection of the
  same revision is verified; withdraw federation first on a scope change.
  Historical data is not erased. Test old/new UID overlap in staff UI queries
  before enabling the new counter shape. Keep existing unrelated pipelines.

CI: `go test -race ./internal/networktelemetry` (existing rest shard) and the
existing API/envtest shard for CRD admission. Before rollout, the integration
owner must fixture-test actual collector and federation rendering, denied GETs,
expiry during disconnect, stale concurrent applies, revocation, restart and
failure between collector/federation updates. This patch grants no RBAC and
does not change the existing static collector or federation.
