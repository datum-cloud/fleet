---
status: implementable
stage: alpha
---

# Device resource metadata

[BMC hardware telemetry](README.md) · [Architecture](architecture.md)

- [Summary](#summary)
- [Motivation](#motivation)
- [Proposal](#proposal)
- [Design details](#design-details)
  - [Metric contract](#metric-contract)
  - [Project attributes](#project-attributes)
  - [Authorization and rollout gates](#authorization-and-rollout-gates)
- [Production readiness review questionnaire](#production-readiness-review-questionnaire)
- [Implementation history](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)

## Summary

Fleet ships an optional policy that tells the platform's `resource-metrics`
service to publish one metadata series per Device. Dashboards use it to show
readable Device names and lifecycle next to hardware readings. It carries no
sensor data.

## Motivation

Hardware series are keyed by UIDs, which people cannot read. Adding display
labels to every sensor series would multiply series and change their identity
whenever a name changed. A separate metadata series lets dashboards join on
the Device UID instead.

## Proposal

Fleet owns the policy content. `resource-metrics` owns observing objects,
evaluating the policy, and emitting the series. The policy is packaged as a
standalone component that Fleet's default deployment does not include. The
sensor pipeline does not depend on it, and it grants no access.

## Design details

### Metric contract

`fleet_device_info` is a gauge of `1` for each observed Device, with four
labels:

| Label | Source | Meaning |
| --- | --- | --- |
| `device` | Device name | API record name, not a serial |
| `namespace` | Device namespace | Namespace in the observed control plane |
| `device_uid` | Device UID | Device record incarnation |
| `lifecycle` | Declared lifecycle | `Active`, `Decommissioning`, `Retired`, or `Unknown` |

A missing or empty lifecycle means `Active`, matching the API default. Any other
value becomes `Unknown`, never ready. The series says nothing about status,
health, capacity, allocation, custody, or installation. No serial, asset tag,
BMC address, MAC, provider identifier, placement, annotation, or arbitrary label
is exported. Deleting a Device stops its series; it does not emit a zero.

### Project attributes

`resource-metrics` adds the Project name and control-plane type to each data
point. It does not add the Project UID. Remote-write label normalization turns
the dotted attribute names into underscores, but the final spelling depends on
the deployment's collector and exporter. Capture a real data point and its
stored series in each environment before writing queries against it.

### Authorization and rollout gates

1. Confirm the installed `resource-metrics` version supports the policy and the
   Fleet Device API exists in the intended Project control planes. The policy is
   cluster-scoped and applies to every discovered Project control plane.
2. Identify the `resource-metrics` principal and how Milo authorizes it. The
   optional project reader role grants Device reads only; it creates no binding.
   It permits full Device reads, including fields the policy does not export.
3. Verify list and watch as that principal in each intended Project, and denial
   elsewhere and for all writes. A failed read must not look like an empty
   inventory.
4. Verify delivery, exact labels, deletion, Device recreation, Project-name
   routing, and cross-Project denial for queries and exports.
5. Enable the policy only after these gates. Roll back by removing the policy and
   the reader role.

## Production readiness review questionnaire

**How is it enabled?** Apply the policy component to the `resource-metrics`
management plane and the reader role to each authorized Project control plane.

**What has been verified?** The shipped expressions are evaluated in tests
against Device objects for every lifecycle state, Device recreation, and
private-field exclusion. The `resource-metrics` runtime, transport, and query
enforcement are not exercised.

## Implementation history

- 2026-11-30: Policy component and reader role.

## Drawbacks

The reader role exposes the whole Device object to `resource-metrics`, even
though only four labels are exported.

## Alternatives

- **Display labels on every sensor series.** Multiplies series and couples
  sensor identity to mutable names.
- **Write metadata into Device status.** Status is not a metrics source.
