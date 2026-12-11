---
status: implementable
stage: alpha
---

# Device BMC telemetry architecture

[BMC hardware telemetry](README.md) · [Hardware exporter](exporter.md) · [Architecture guide](../../architecture/README.md)

- [Summary](#summary)
- [Motivation](#motivation)
- [Proposal](#proposal)
  - [User stories](#user-stories)
  - [Architectural overview](#architectural-overview)
- [Design details](#design-details)
  - [Responsibilities and ownership](#responsibilities-and-ownership)
  - [Platform Telemetry integration](#platform-telemetry-integration)
  - [Attribution](#attribution)
  - [Device and configuration lifecycle](#device-and-configuration-lifecycle)
  - [Reconciliation](#reconciliation)
  - [Stable sensor identity](#stable-sensor-identity)
  - [Collection routes and credentials](#collection-routes-and-credentials)
  - [Desired outputs](#desired-outputs)
  - [Metrics and presentation](#metrics-and-presentation)
  - [Historical visibility](#historical-visibility)
  - [Acceptance tests](#acceptance-tests)
- [Production readiness review questionnaire](#production-readiness-review-questionnaire)
- [Implementation history](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure needed](#infrastructure-needed)

## Summary

Fleet configures one shared hardware exporter and OpenTelemetry Collector per
site from its registered Devices. The Collector attributes each sample to the
Device's inventory-owning Project and sends it to the Platform Telemetry Service
over Prometheus Remote Write. Platform Telemetry owns storage, Project-scoped
queries, retention, and customer exports. Fleet produces telemetry; it does not
distribute it.

The Fleet manager does the reconciliation when it is given a hardware telemetry
configuration. It writes desired configuration; the deployment owner applies it
and restarts the shared workloads.

## Motivation

Registering a Device should be enough to collect its hardware readings, without
hand-editing scrape jobs and without a second metrics delivery or authorization
system. Device lifecycle belongs to Fleet; telemetry storage and access belong
to Platform Telemetry.

### Goals

- Collect fan speed and temperature for eligible Devices in an authorized
  inventory scope.
- Use one shared exporter and Collector per site, with attribution in the
  Collector.
- Deliver through Platform Telemetry's supported ingestion path.
- Keep sensor identities stable, keep source timestamps, keep missing readings
  missing, and verify BMC TLS.
- Follow Device registration, updates, and removal without per-Device edits.

### Non-goals

New metrics storage, customer query APIs, an export-policy controller,
per-Device workloads, BMC account provisioning, host power operations, and
allocation-scoped consumer metrics. This proposal does not add OTLP metrics to
Platform Telemetry's logs gateway.

## Proposal

The Fleet manager turns inventory and protected site inputs into exporter
targets and Collector scrape configuration. The Collector sends attributed
samples to Platform Telemetry with Prometheus Remote Write. The telemetry
deployment owner supplies the ingestion endpoint and its access requirements.

### User stories

- An operator registers a supported Device with approved credentials and trust.
  Its Project receives hardware metrics without hand-edited scrape jobs.
- A Project user queries and exports hardware metrics through Platform
  Telemetry, alongside their other metrics.
- An operator retires a Device. Fleet removes its collection configuration
  without deleting history or touching unrelated configuration.
- An operator filters dashboards by hostname, Project name, and rack, without
  learning inventory UIDs.

### Architectural overview

![Fleet configures the existing shared exporter and OpenTelemetry Collector; BMC samples flow through shared ingestion and Project queries](diagrams/shared-pipeline.svg)

Arrows in the data plane show sample flow. The exporter makes bounded,
read-only BMC requests; the Collector scrapes the exporter. Customers and
dashboards never reach the BMC network or BMC credentials.

The unit of deployment is the site pipeline. A Device registration never
creates a workload.

## Design details

### Responsibilities and ownership

| Component | Responsibility |
| --- | --- |
| Fleet inventory | Device identity, lifecycle, BMC endpoint, and owning Project. |
| Credential and trust owner | Dedicated read-only BMC credentials and verified key pins, delivered as protected inputs outside Git. Registration creates neither. |
| Fleet manager | Read authorized inventory on a timer, discover supported sensors through the exporter, keep stable component numbers, and write matching exporter and Collector configuration. |
| [Hardware exporter](exporter.md) | Read Redfish, check physical and sensor identity, gate every BMC request through durable admission, and expose timestamped readings. It does not decide ownership. |
| OpenTelemetry Collector | Scrape the exporter, apply Project, Device, and component attribution from Fleet's configuration, filter, and remote-write. |
| Platform Telemetry | Ingestion, storage, Project-scoped queries, retention, and customer exports. |
| Deployment owner | Install and run the shared workloads, certificates, network policy, and configuration delivery; apply desired configuration and restart workloads. |

Each configuration surface has one writer. The manager never patches
Deployments, restarts workloads, or writes Secrets another controller manages.

### Platform Telemetry integration

These capabilities come from the `milo-os/telemetry` repository at commit
`bae2a1901a5dec61e8a01eb4cf28fd7c962b4a30`. They describe checked-in
configuration, not a running deployment.

| Capability | Repository contract | Fleet implication |
| --- | --- | --- |
| Metrics storage | VictoriaMetrics, separate from the logs pipeline. | Send to the metrics ingestion path. |
| Collector export | Node collectors use a Prometheus Remote Write exporter to vmagent. | Reuse the protocol; confirm the site endpoint and access. |
| OTLP gateway | Accepts OTLP/gRPC but runs only a logs pipeline. | Do not send metrics to it. |
| Project queries | Queries are constrained by the Project-name label. | Keep that label. UID and authority labels add identity, not authorization. |
| Customer exports | ExportPolicy exports a Project's metrics with Prometheus Remote Write. | Fleet adds no second export mechanism. |

Sources: [Telemetry architecture][telemetry-architecture],
[shared Collector configuration][telemetry-collector],
[OTLP gateway configuration][telemetry-gateway],
[query isolation][telemetry-query], and [ExportPolicy][telemetry-export].

The Project-routing label is `resourcemanager_datumapis_com_project_name`. The
Collector configuration keeps it and the other product labels through
remote-write translation. Before rollout, the telemetry owner supplies the
ingestion endpoint, network route, sender authentication, and accepted labels,
and confirms that the store remote write feeds is the store Project queries and
ExportPolicy read.

### Attribution

The manager decides which Device a target represents and which Project owns it.
The Collector applies that decision through generated relabel rules: Project
name, UID and authority, Device name and UID, sensor component, and visibility.
Labels the BMC or exporter supply never decide ownership. A Project label names
the intended owner; it does not authorize a query.

The generated Collector pipeline:

1. Drops any incoming component label, then matches each exact sensor tuple
   (family, ID, name, units, context) to its component number.
2. Keeps only matched sensors, renames the two families, and sets the six
   identity labels from the assignment.
3. Keeps only the metric name and the seven product labels.
4. Drops anything that is not one of the two families, negative fan speeds,
   and non-finite values, and clears resource and scope attributes.
5. Remote-writes without target info, scope info, suffixes, or extra labels.

### Device and configuration lifecycle

![The Fleet manager supplies desired configuration after Device changes; the deployment owner applies it to the shared pipeline](diagrams/shared-target-lifecycle.svg)

1. **Register.** A Device in a configured Project namespace is eligible when it
   is Active, has a canonical system UUID and an HTTPS BMC endpoint, and has
   exactly one matching protected credential.
2. **Discover.** The manager sends bounded, read-only Redfish requests through
   the exporter's executor listener. It checks the system UUID and Chassis
   association and maps legacy Thermal fans and temperatures on single-system
   BMCs. Unsupported hardware fails discovery; it is not silently included.
3. **Configure.** The manager compiles the target assignment and its Collector
   scrape job from the same discovery result and composes every eligible target
   into the site's baseline configuration, keeping unrelated targets and jobs.
4. **Apply.** The deployment owner applies the matching exporter and Collector
   configuration and restarts them. Fleet's output alone does not prove
   application or delivery.
5. **Update or remove.** Identity, ownership, credential, route, or sensor
   changes withdraw the old target first. Retiring or deleting a Device removes
   its target and Collector job.

The exporter reads its inputs at startup, so every applied change restarts it
and briefly interrupts other targets on the site.

### Reconciliation

The manager reconciles hardware telemetry only when it is started with a
hardware telemetry configuration. It runs under the manager's leader election
as one work item: every input change converges the whole site configuration.

- **Periodic passes.** After each successful pass the reconciler requeues itself
  after `reconcileIntervalSeconds` (1 to 3600). Each pass lists Devices in every
  configured Project namespace and reads the Project, credentials, state
  records, and baseline directly. It does not watch any of them, so a change
  takes effect on the next pass, up to one interval later.
- **Rediscovery.** BMC sensor layouts have no event source. A pass skips
  rediscovery for a target whose inputs are unchanged and whose last discovery
  is younger than `refreshIntervalSeconds` (1 to 86400). Rediscovery therefore
  happens on the first pass after that age, so its effective period is the
  refresh interval rounded up to the reconcile interval.
- **Retries.** A failed pass returns an error, and the controller-runtime
  default exponential backoff applies. `reconcileIntervalSeconds` does not cap
  it.
- **Known gap.** Fleet services otherwise use watches and reconcilers rather
  than list loops. Moving this reconciler to metadata watches on Devices, Secrets,
  and state records, with timed requeue only for rediscovery, is not done.

Inventory scope is explicit configuration and is independent of Metal
engagement. A failed inventory read is never treated as an empty inventory.

### Stable sensor identity

The manager keeps a small durable record per Device that maps each BMC sensor to
its component number. A restart or a different response order never renames a
series, and a removed component number is never reused for a different sensor
within that Device's lifetime. It is not a lease, an ownership history, or a
second inventory. Mappings are saved before configuration uses them, and they
are not carried across Project identities.

### Collection routes and credentials

Each Device's protected credential carries the BMC username, password, key pin,
and the inventory endpoint it applies to, which must equal the Device's BMC
endpoint. It can also carry an approved collection route, an HTTPS origin used
instead of the inventory endpoint, for example through a site gateway. Only the
credential owner supplies a route; it is never derived from Device labels. A
malformed route rejects the credential rather than falling back.

Duplicate endpoints, system UUIDs, or effective collection origins across
Devices reject the affected Devices before any BMC contact. Changing the route
or credential withdraws the old target before a new discovery. Durable state
records hold no credentials.

### Desired outputs

The manager writes two Secrets that it owns, distinct from its inputs:

- the exporter output: exporter configuration, assignment files, and the
  baseline's auxiliary files;
- the Collector output: only the Collector configuration. BMC credentials and
  exporter files never enter it.

Both carry the same revision digest and the list of state records they depend
on. The deployment owner rejects a mixed pair; two Secret writes are not atomic.
If TLS inputs are missing or incomplete, the manager publishes the baseline
without generated targets. Removing configuration neither revokes a BMC password
nor proves a process reloaded it.

The deployment owner keeps the exporter and Collector mounts separate, denies
the Collector access to exporter Secrets, disables service-account tokens, and
applies the intended network and TLS policy.

### Metrics and presentation

The inventory-owning Project receives these families for its Devices,
regardless of allocation or custody state:

| Exporter family | Published family | Unit |
| --- | --- | --- |
| `idrac_sensors_fan_speed` | `datum_fleet_device_hardware_fan_speed_rpm` | RPM |
| `idrac_sensors_temperature` | `datum_fleet_device_hardware_temperature_celsius` | Celsius |

The Collector's rename path is the writer this architecture configures. The
[publisher](publisher.md) also emits these families, which is a known
[gap](publisher.md#known-gap-two-writers): one writer is intended, and which
stays is undecided. Each sample carries exactly
seven labels:

| Label | Meaning |
| --- | --- |
| `resourcemanager_datumapis_com_project_name` | Project routing name |
| `project_uid` | Project lifetime UID |
| `project_authority` | Authority of the Project identity |
| `device` | Device name, as the owner sees it |
| `device_uid` | Device incarnation UID |
| `component` | Stable sensor number, 0 to 4095, per Device and family |
| `visibility` | Always `inventory_owner` |

No address, serial, raw sensor name, site, allocation, or transport label is
published. Samples keep the exporter's observation timestamp. Missing and
non-finite readings and negative fan speeds are absent; zero and negative
temperatures are valid. Samples older than the configured maximum age, between
1 and 600 seconds, are dropped at the exporter. Power, health, inventory, and
diagnostic families are not published to Projects.

The separate [resource metadata feed](resource-metadata.md) supplies readable
hostnames, Project names, and rack selectors for dashboards. UIDs stay the
identity keys. Missing display metadata never blocks collection or changes
attribution.

### Historical visibility

This is current-sample attribution, with no backfill. Stored samples keep their
original Project and Device labels. A replaced Device has a new UID, and a
recreated Project has a new UID, so neither relabels old samples. Already queued
samples are delivered with their original labels.

Queries and exports are authorized by Project name. If a Project name is reused,
the new Project can read history from the earlier Project of that name. The UID
labels record provenance but do not enforce isolation. UID-scoped query and
export controls are deferred.

### Acceptance tests

Acceptance needs evidence from a test environment that:

- registering another supported, credentialed Device adds both families without
  editing scrape jobs;
- retiring it stops new collection;
- updates and restarts converge without duplicate targets or changed component
  numbers;
- attribution, Project-scoped queries, ExportPolicy, and dashboard selectors work
  for several Devices, with denial for other Projects;
- combined discovery and scrape load stays within each BMC's session budget.

Synthetic tests and rendered configuration do not prove these outcomes.

## Production readiness review questionnaire

### Feature enablement and rollback

**How is it enabled?** The manager is started with `--hardware-telemetry-config` after inventory scope, credentials, pins, and the ingestion
contract are verified. The flag alone does not deliver anything until the
deployment owner applies the outputs.

**How is it disabled?** Remove the configuration and restart the manager, then
apply the baseline configuration without generated targets. Stored and queued
samples are not purged.

### Rollout, upgrade and rollback planning

**What can fail?** A shared restart interrupts other targets. A partial apply
produces mismatched revisions. A wrong destination can accept writes that never
reach Project queries.

**What has been verified?** Synthetic controller, discovery, rendering, and
exporter tests. Rollout, upgrade, and rollback in a live pipeline are not yet
verified.

### Monitoring requirements

**What indicates success?** Reconciles converge, scrapes and exports succeed,
and fresh samples appear in the owning Project.

**What indicates failure?** Repeated discovery failures, blocked servers in the
exporter's admission store, scrape or export failures, stale or missing
readings, duplicate delivery, or wrong attribution. No production SLO exists
yet.

### Dependencies and security

**Which dependencies are required?** Inventory read access in the configured
Project namespaces, reachable BMCs, protected read-only credentials and pins,
the shared exporter and Collector, and a verified Platform Telemetry ingestion
and query path.

**Who enforces access?** Fleet controls collection inputs and attribution.
Platform Telemetry enforces query and export access.

## Implementation history

- 2026-11-29: Gated exporter collection and fixed-device proof.
- 2026-12-01: Shared exporter and Collector, with attribution in the Collector
  and the Platform Telemetry producer boundary.
- 2026-12-02: Discovery routed through the exporter's durable admission.
- 2026-12-10: Documentation corrected: the manager's reconciler polls on a
  timer rather than watching.

## Drawbacks

A shared configuration update interrupts every target on the site. The platform
ingestion contract must be verified at each site. Both are cheaper than
per-Device workloads and a second distribution system.

## Alternatives

- **Per-Device exporter and Collector workers.** Isolates updates but adds
  workload orchestration.
- **Fleet-managed per-Device federation.** Couples inventory lifecycle to
  downstream distribution.
- **Send metrics to the OTLP logs gateway.** Its pipelines do not accept metrics.
- **Static configuration.** Does not follow registration or removal.

## Infrastructure needed

Each site needs the exporter and Collector, protected credential delivery, the
scraper and executor PKI, management-network reachability, and durable storage
for the exporter's admission store. Platform Telemetry supplies the metrics
endpoint and its access requirements.

[telemetry-architecture]: https://github.com/milo-os/telemetry/blob/bae2a1901a5dec61e8a01eb4cf28fd7c962b4a30/docs/architecture/README.md
[telemetry-collector]: https://github.com/milo-os/telemetry/blob/bae2a1901a5dec61e8a01eb4cf28fd7c962b4a30/config/node-collector/collector.yaml
[telemetry-gateway]: https://github.com/milo-os/telemetry/blob/bae2a1901a5dec61e8a01eb4cf28fd7c962b4a30/config/collectors/gateway-collector.yaml
[telemetry-query]: https://github.com/milo-os/telemetry/blob/bae2a1901a5dec61e8a01eb4cf28fd7c962b4a30/docs/architecture/query-layer.md
[telemetry-export]: https://github.com/milo-os/telemetry/blob/bae2a1901a5dec61e8a01eb4cf28fd7c962b4a30/docs/architecture/export-policies.md
