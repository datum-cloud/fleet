# Acceptance tests

Required validation for the [device placement enhancement](README.md). Run
them against a real API server with the registration webhook, the capacity and
move controllers, commissioning, network attachment and delivery against the
simulator, and the inventory source. No implementation tests exist yet.

The end-to-end scenario upgrades a synthetic claim-model record set with
allocations, adopted machines and planned capacity, moves a reserved server
between two racks of one location, moves another between two sites, corrects a
third, and delivers a planned server to a waiting Machine.

## Placements

- **A second placement for the same Device:** Refused, because its name must
  equal the Device's.
- **Two writers update one placement at once:** One write wins and the other
  is told to retry.
- **A placement names a rack or facility that does not exist, or a height that
  differs from the model:** Refused.
- **A placement is deleted:** The Device is unplaced, its capacity reports
  `NotPlaced`, and no new operation is routed to it.
- **A placement is deleted and recreated, or force-replaced:** It does not
  look like a move; a Device that had moved still needs its placement check.
- **A Device is deleted and recreated under the same name:** Its placement and
  moves were deleted with it.
- **A placement without an owner reference, or with a stale one:** Refused.
- **Two placements cover the same rack units:** Both report `Overlaps`, and
  admission warns.
- **The single-object rules without the registration webhook:** Still
  enforced.

## Moves and corrections

- **A move is created:** It is pending, its origin equals the current
  placement, and nothing else changes.
- **A move's target is changed while pending:** Accepted. After completion:
  refused.
- **A second pending move for the same Device, or a target equal to the
  current placement:** Refused, naming the existing move.
- **A move is completed:** The placement names it, the Device's cables are
  replaced by the move's connections, the move reports `MoveCompleted`, and
  the capacity reports `PlacementCheckRequired`.
- **`moveRef` set to a move that is not pending, belongs to another Device, or
  whose target differs:** Refused.
- **Completing a move stops after the placement write:** The server is not a
  candidate and network attachment refuses it.
- **A correction:** The placement changes without `moveRef`; no check is
  required, no cable changes, and an allocated server's Machine is
  unaffected.
- **A correction reaches a pending move's target:** The move reports
  `Corrected` and nothing downstream changes.
- **Evidence alone is edited:** Nothing downstream changes.
- **A wrong correction is reverted:** Nothing downstream changes.
- **A completed move is deleted while its Device exists:** Refused.
- **A row rebuild where targets are occupied by servers moving out:**
  `OccupantMovingOut`, not an overlap.
- **The move controller is stopped:** Moves stay pending; nothing that
  decides a sale changes.

## Placement check and downstream effects

- **A placement check passes after a move:** The capacity is `Prepared` again
  and its reservation is unchanged.
- **A move completes while a placement check runs:** That check does not make
  the capacity prepared.
- **A Device that has never moved:** Needs no placement check; adopted
  capacity is unaffected.
- **Network attachment for an unallocated Device with an outstanding check:**
  Refused.
- **Planned connections exist before completion:** Network attachment at the
  current placement is unaffected.
- **A move between sites with an operation in flight:** The operation finishes
  at the site that admitted it; the next goes to the new site.
- **A server is moved to a storage facility:** `Placed=False`, `NotRacked`.
- **A facility with no location:** `Placed=False`, `PlacementUnresolved`.
- **A move to another location:** `InOtherLocation`; after staff change
  `locationRef` while disabled, the capacity is placed again.
- **The allocator commits while the capacity controller has not seen a move:**
  It reads the placement and commissioning itself and does not commit.

## Servers a customer holds

- **Completing a move of a held server without an override:** Refused.
- **With an override:** Accepted; `MovedWhileAllocated` is `True`, power and
  console operations still go to the bound site, new network attachments and
  installs are refused with a reason on the Machine, existing attachments
  remain, and after release a placement check is required.
- **A correction of a held server across sites:** Operations still go to the
  bound site.

## Devices and planned hardware

- **A planned Device records an identity and BMC endpoint, and changes
  them:** Accepted while planned.
- **The move to `Active` without a discovery match:** Refused.
- **The identity is changed after `Active`:** Refused.
- **The identity's serial differs from `expectedSerial`:** Admission warns.
- **A planned Device's model is changed:** Accepted. After `Active`: refused.
- **A planned Device and its capacity are deleted, in that order or the
  other:** Accepted, and registration is not blocked afterwards.
- **Registration while planned-Device capacity exists:** Not blocked.
- **A Machine requests a reserved planned server:** It is accepted, claims
  quota, reports `AwaitingDelivery`, and is never bound or ready.
- **The server arrives:** After the identity matches, the Device is made
  active, the move is completed, commissioning passes and the capacity is
  enabled, the waiting Machine binds it, and the reservation was never
  rewritten.
- **A capacity is repointed to a spare while disabled and unallocated:**
  Accepted, the UID annotation follows, and the reservation is kept.
- **Repointing while enabled or allocated, or to a Device another capacity
  names:** Refused.
- **`Delivered` on capacity that was never planned:** `True`, `NotPlanned`.
- **The UUID completer runs on an active Device:** It still adds a missing
  system UUID.

## Inventory source

- **First import:** It creates Devices and placements.
- **A later location change in the source:** It creates one pending move
  labelled as the source's, and leaves the placement unchanged.
- **The source changes again, or returns to the recorded placement:** It
  updates or deletes its own move.
- **The source writes an existing placement:** Refused.
- **A planned or staged source device with no serial:** A planned Device with
  a pending move, and no capacity.

## Upgrade

- **Dry run:** It reports every Device to be placed, every claim it cannot
  convert, and every server whose `Delivered`, `Placed` or `Prepared` would
  change.
- **Devices with a complete reported placement, an incomplete one, or only a
  claim:** Each gets the matching placement and evidence.
- **A claim with two Devices that are not retired:** Not converted, and
  reported.
- **A claim with no Device and planned capacity on it:** A planned Device and
  a pending move are created, and the capacity names the new Device.
- **Allocated and adopted servers:** No record of theirs is written, and they
  stay bound, prepared and routed to their site.
- **The conversion stops partway and runs again:** It completes without
  duplicating any record.
- **A writer left running:** The second dry run reports what it wrote.
- **Rollback from the intermediate release:** The previous release works on
  the untouched claims.
