---
status: provisional
stage: alpha
---

# Opaque inventory names

- [Summary](#summary)
- [Motivation](#motivation)
- [Proposal](#proposal)
- [Design details](#design-details)
- [Moving existing records](#moving-existing-records)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)

## Summary

Every inventory record gets a short random ID as its resource name, such as
`k7m2x9q4ab`. The ID says nothing about the record or the system it was
imported from.

Devices lose their display names: servers are replaceable, and are found by
position and serial number. Every other kind keeps its display name. People go
to a Site, Facility or Rack, and need to recognize it.

A customer's server takes its hostname from their Machine, not from the
hardware underneath it.

Everything below is proposed, except the API check on the name format. That
check is implemented as an opt-in part of a deployment, to be turned on once
every record has moved. See the
[implementation status](../../development/README.md#inventory-names).

## Motivation

Servers are replaceable. A display name such as `gpu-b` suggests otherwise: it
states a role that can change and invites people to treat one server as
special.

Resource names have a different problem. Imported records are named after the
system they came from, which ties Fleet's own identifiers to that system and
makes them long.

The Device name also becomes the hostname of the installed OS. A customer sees
the provider's name for the hardware, and the next customer of that server
sees the same one.

### Goals

- One short name format for every inventory kind, however the record was made.
- Nothing in the name about model, role, location or source system.
- Importing the same source record twice never creates a second Fleet record.
- A customer's hostname says nothing about the hardware or its past use.

### Non-goals

- Changing which names the API accepts for anything outside the inventory, such
  as Machines.
- Renaming assets in the system they are imported from.

## Proposal

### User stories

- A staff member reads a Device ID from a log or chat message and finds the
  server by typing ten characters.
- A technician is sent to a rack by its display name, then to a position, with
  a serial number to check. They do not need any ID.
- A customer creates a Machine called `worker-1`, and the server comes up as
  `worker-1`. Reinstalling the Machine keeps that hostname.
- A customer who does not care about the name accepts the suggested one.

### What people see

| Kind | Resource name | Display name |
| --- | --- | --- |
| Device | Random ID | Removed. Lists show the model, rack and position, with the ID |
| Site, Facility, Rack | Random ID | Kept, and shown wherever the record appears |
| Planned slot, Cable, power panel, power feed | Random ID | Kept |
| Manufacturer, hardware model | Random ID | Kept |

Two records take their name from another and change with it: a host report is
named after its Device, and capacity after its planned slot.

## Design details

### The ID

- Ten characters: a letter, then nine letters or digits.
- Lowercase Crockford base32, which leaves out `i`, `l`, `o` and `u`.
- The first character is a letter so that YAML never reads an ID as a number.

This gives about 770 trillion IDs. With 100,000 records of one kind, the chance
that any two match is under one in 100,000. If it happens, the API refuses the
second create and the writer picks another ID.

Whoever creates the record picks the ID once, at random. Where records are kept
in files, the ID is written in the file. The API refuses an inventory record
whose name is not in this format.

### Importing

A random ID cannot be worked out again from the source, so the importer finds
its records by the source ID it already labels them with.

1. Look up the record by source system and source ID, reading from the API
   rather than a cache.
2. If one exists, update it. If none does, create it with a new ID, with the
   source label in the same request.
3. If more than one exists, change nothing and report it.

Only one importer may run for each source at a time. Two running together could
both find nothing and create the same record twice.

References between records work the same way: the importer looks up the rack a
Device is in by source ID, and writes that rack's Fleet name.

A Device's serial number and system UUID cannot change. If the source shows a
different serial for a Device, the importer changes nothing and reports it. A
person decides whether the hardware was replaced. If so, they retire the old
Device, and the importer ignores retired Devices when it looks for a match, so
it creates a new one.

### Hostnames

| Installation | Default hostname |
| --- | --- |
| For a customer's Machine | The Machine's name |
| By staff, with no Machine | The Device ID |

Fleet records the hostname on the installation request when it creates it, so
the site needs no access to the customer's Machine. The customer's bootstrap
configuration can still set another hostname. A Machine name that is not a
valid hostname sets none, and the image's default applies.

### Suggested Machine names

The portal requires a name for each new Machine and offers none. It will fill
in a suggestion, such as `machine-x7k2p`, that the customer can change before
deploying. The form says that the name also becomes the server's hostname.

The `machine-` prefix keeps the suggestion from looking like a Device ID. The
API does not change: a request without a name is still refused unless it asks
Kubernetes to generate one.

## Moving existing records

A Kubernetes object cannot be renamed, so each record is deleted and created
again. This changes records only. Nothing is sent to a server.

The whole inventory moves at once, because the records refer to each other by
name and some of those references cannot change. Capacity names its planned
slot, so it is registered again too, with its reservation.

**Move a server only while no allocation holds it.** A server that runs a
workload Fleet has not adopted can be moved. Once an allocation holds it, wait
for the release: Fleet cannot finish releasing a server whose Device was
deleted, and removing the allocation first wipes the drives.

1. Confirm that no allocation holds a Device and no operation is running.
   Block new ones until the move ends.
2. Stop the importer. Save every record, including capacity reservations and
   any details people entered by hand.
3. Disable and delete the capacity.
4. Retire and delete the Devices, then delete the planned slots, Cables, power
   records, Racks, Sites, Facilities and hardware catalog.
5. Create the Facilities and Sites with new IDs, and update every file and
   setting that refers to the old names.
6. Start the importer version that uses random IDs. It creates the Racks,
   hardware catalog, slots, Devices, Cables and power records.
7. Restore the details people entered by hand.
8. Point each BMC credential at the new Device ID. Its approved key stays
   valid.
9. Wait for discovery to match each server's identity and record its system
   UUID again.
10. Register the capacity and its reservations again.
11. Turn on the API check for the name format. Turning it on earlier would
    block updates to records that still have old names.

Activity and operation history stays under the old names.

The [inventory move runbook](../../operations/inventory-move.md) gives the
commands and checks for each step, and where the code differs from this plan.

## Drawbacks

- People must look up an ID to learn what it refers to.
- If the inventory is lost and imported again, every record gets a new ID.
  Restoring a backup keeps the old ones.
- The importer must look up a record before it creates one, and must not run
  twice at once.

## Alternatives

- **An ID worked out from the source record.** It needs no lookup, but ties
  Fleet's names to the source system, which this proposal removes.
- **An ID worked out from the serial number.** Places have no serial, nor do
  some Devices, such as patch panels.
- **A prefix, such as `hw-`.** The API path, the portal and most logs already
  say what kind of record a name belongs to.
- **The system UUID.** Only servers have one. It is long, and is often unknown
  when a Device is first recorded.
- **A hostname for each installation.** It would change on every reinstall and
  break the customer's monitoring and cluster membership.
