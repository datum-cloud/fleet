---
status: provisional
stage: alpha
---

# Network telemetry for every interface on a Device

[Documentation overview](../../README.md) · [Device BMC telemetry architecture](../hardware-telemetry/architecture.md)

- [Summary](#summary)
- [Motivation](#motivation)
- [What exists today](#what-exists-today)
- [Proposal](#proposal)
  - [Physical ports and logical interfaces](#physical-ports-and-logical-interfaces)
  - [Collection follows inventory](#collection-follows-inventory)
  - [Graceful change](#graceful-change)
  - [What is stored](#what-is-stored)
  - [What staff see](#what-staff-see)
  - [Cables on a broken-out port](#cables-on-a-broken-out-port)
- [Ownership](#ownership)
- [Alternatives](#alternatives)
- [Rollout](#rollout)
- [Open questions](#open-questions)

## Summary

Fleet staff can see receive and transmit rates for the interfaces of one
switch. That switch was set up by hand. Nothing adds the next one, and
inventory records a switch's configured lanes as if they were hardware.

This proposal has two parts.

- **Inventory records hardware. The device reports interfaces.** A physical
  port is a cage on the faceplate. A logical interface is whatever the switch's
  configuration exposes on it. Fleet stops recording logical interfaces and
  shows the ones the device reports.
- **Collection follows inventory.** Every network Device that has a management
  address and a telemetry credential is collected, on every interface it
  reports. Adding, changing or removing one Device never interrupts another
  Device's telemetry, and never touches BMC telemetry.

## Motivation

One record type, the network port, stands for two things today.

| | Physical port | Logical interface |
| --- | --- | --- |
| What it is | A cage on the faceplate | What the configuration exposes |
| Examples | A QSFP cage, an SFP+ cage, the management port | A breakout lane, a port channel, a VLAN interface |
| Where it comes from | The device type | The running device |
| When it changes | When hardware changes | When someone reconfigures the device |
| What attaches to it | A transceiver and a cable | Traffic counters |

The two do not map one to one. A breakout turns one port into four interfaces.
A port channel turns several interfaces into one.

Recording both as ports has three costs:

- **Inventory drifts from the device.** A recorded lane stays after the port is
  no longer broken out. Staff then see a port with no traffic and cannot tell a
  fault from a stale record.
- **Lanes have no place on the faceplate.** Only a device type's ports carry a
  face and a cell, so a lane shows as unplaced.
- **Some interfaces have nowhere to go.** Port channels and VLAN interfaces are
  collected but match no port, so staff never see them.

### Goals

- Collect every interface a network Device reports, with no per-port setup.
- Add a Device to collection by recording it, not by editing a collector.
- Lose no samples for any Device when collection changes.
- Show each interface under the physical port that carries it.

### Non-goals

- Configuring a switch. Fleet reads interfaces and does not write them.
- Recording customer attachment or routing. Those stay with the network
  service that owns them.
- Health, errors, optics and link state. This proposal covers traffic counters
  only. The same collection path can carry more later.
- Alerting on traffic.

## What exists today

- One switch reports receive and transmit counters for every interface it has,
  once a minute. The collector that reads it is separate from BMC telemetry.
- The staff view matches an interface to a recorded port by the name the device
  reports, when it reads. No mapping is stored.
- The collector, its credential and the network path to the switch were each
  set up by hand for that one switch.
- The importer records every interface the source inventory lists for a Device
  as a network port, lanes included.

## Proposal

### Physical ports and logical interfaces

**Inventory holds physical ports only.** A Device's network ports are the ports
of its device type: one per cage, plus the management port. Each has a face and
a cell. The importer stops creating a port for a lane.

**Interfaces are observed.** The set of interfaces a Device has is whatever it
reported most recently. Fleet does not record them, so they cannot go stale. A
port that is reconfigured from four lanes to one shows one interface on the
next reading.

**An interface finds its port by name.** The name a device reports for an
interface identifies the port that carries it and, for a breakout, the lane.
The staff view groups interfaces under that port when it reads. An interface
that names no port, such as a port channel or a VLAN interface, is listed with
the Device and not on the faceplate.

How a name maps to a port differs by vendor. The rule for each supported
network operating system is part of Fleet, kept in one place, and tested
against the names real devices report. A name the rule does not recognise is
shown with the Device, never dropped.

### Collection follows inventory

A network Device is collected when it has both:

- a management address, which the address manager allocates and Fleet reads;
- a reference to a read-only telemetry credential.

Nothing else is configured per Device, and nothing is configured per port. The
protocol's standard port is assumed. The collector asks the Device for its
whole interface table on every reading, so a new lane or port channel appears
without any change in Fleet.

Fleet keeps the collector's list of Devices in step with inventory. It watches
Device records and updates the list when one qualifies, changes its address or
credential, or stops qualifying.

A Device with no management address or no credential is not collected, and the
staff view says which of the two is missing.

### Graceful change

A change to the list must not cost any Device a sample.

- **Network collection is separate from BMC telemetry.** A network Device
  joining or leaving never restarts BMC collection, and a BMC change never
  restarts network collection.
- **Changes overlap.** The new collector starts and reads successfully before
  the old one stops. Counters are cumulative, so a reading taken by both is
  harmless and a rate computed across the change is correct.
- **In-place reload later.** The collector's maintainers are building a reload
  that restarts only the parts whose configuration changed. Fleet adopts it
  when it is stable. Until then, overlap gives the same result.

One site's collector failing affects that site only.

### What is stored

Two cumulative counters per interface: bytes received and bytes transmitted.
Each sample carries the site, the Device and the interface name the device
reported.

That is all. A reading is trusted as delivered. There is no separate proof of
which Device produced it and no verification step in the staff view. The
collector reaches a Device at the address inventory records for it, over a
path only Fleet's collectors can use.

Rates are computed when read, not stored.

### What staff see

On a Device:

- **The faceplate** draws physical ports. A port shows the combined rate of the
  interfaces it carries.
- **The ports table** lists each physical port once. A broken-out port expands
  to its lanes, each with its own rate.
- **Other interfaces** such as port channels and VLAN interfaces are listed
  separately, each with its rate.
- **The device total** adds up physical ports only. A port channel repeats the
  traffic of its members, so counting both would double the total.

A port with no interface in the latest reading shows no rate.

### Cables on a broken-out port

A breakout cable has one end in one port and up to four far ends. Today each
far end is recorded against a lane, which is a port record this proposal
removes.

A cable end names a physical port and, when the cable is a breakout, a lane
number. The lane number describes the cable, not the configuration: it says
which strand of the cable this is. It stays correct when the port's
configuration changes.

## Ownership

| What | Owner |
| --- | --- |
| Device types and their ports | Catalog |
| A Device's ports and cables | Inventory |
| A Device's management address | Address manager |
| A Device's telemetry credential | The site's secret store |
| The collector's list of Devices | Fleet, from inventory |
| A Device's interfaces and their configuration | The device and whoever configures it |

## Alternatives

**Record logical interfaces with a parent port.** Keeps lanes in inventory and
links each to its cage. Rejected because the record still drifts whenever the
device is reconfigured, and something would have to keep it in step.

**Add breakout lanes to the device type.** Rejected because breakout is
configuration of one Device, and every Device of that model shares the type.

**Store the interface-to-port mapping.** Rejected for the same reason as
recording interfaces. Matching by name on read needs no writer.

**Prove which Device produced a reading.** An earlier draft added an identity
sample and a check in the staff view. Rejected as more than the staff view
needs.

**A different collector with built-in target discovery.** It would reload its
target list without a restart. Rejected because overlap already gives gapless
change, and one collector for BMC and network telemetry is less to run.

## Rollout

1. Group interfaces under physical ports in the staff view by name, and list
   the rest separately. No data change.
2. Let a cable end carry a lane number. Import breakout cables that way.
3. Stop importing lanes as ports. Remove the lane ports already recorded.
4. Generate the collector's list from inventory for the one Device collected
   today, and confirm nothing changes.
5. Collect a second Device by recording it, and confirm the first loses no
   samples.

Steps 1 to 3 and steps 4 to 5 do not depend on each other.

## Open questions

- **Reaching a new Device at a site.** Today the site's network path is opened
  per Device by hand, and changing it restarts BMC access for the site. Adding
  a Device must not do that. The path needs to cover a site's management
  network as a whole.
- **Where the management address comes from before the address manager owns
  it.** A separate proposal covers that ownership. This one needs only one
  address per Device.
- **Devices that share a credential.** Whether a site has one telemetry
  credential or one per Device.
- **Names on other network operating systems.** The name rule is known for one
  vendor. Each further vendor needs its own before its Devices group correctly.
