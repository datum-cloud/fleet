# Acceptance tests

Required validation for the [device placement enhancement](README.md). Run
them against a real API server with the registration webhook, the capacity and
move controllers, network attachment and delivery against the simulator. No
implementation tests exist yet.

The end-to-end scenario converts a synthetic claim-model record set with
allocations and planned capacity, moves a reserved server between two racks of
one location, moves another between two sites, and delivers a planned server
to a waiting Machine.

## Bindings

- **A second binding for the same Device:** Refused, because its name must
  equal the Device's.
- **Two writers update one binding at once:** One write wins and the other is
  told to retry.
- **A binding's `deviceRef` is changed:** Refused.
- **A binding is deleted:** The Device is unplaced, its capacity reports
  `LocationUnknown`, and no new operation is routed to it.
- **A Device is deleted and recreated under the same name:** Its binding and
  moves were deleted with it; the new Device has none.
- **A rack-unit binding's height differs from the Device's model:** Refused.
- **The rules on the binding's own fields without the registration webhook:**
  Still enforced.

## Moves

- **A move is created:** It is `Pending`, and the Device's binding is
  unchanged.
- **The binding reaches the target:** The move becomes `Completed` and records
  the binding generation.
- **A second pending move for the same Device, or a move to the current
  placement:** Refused.
- **A pending move is deleted:** The plan is cancelled; nothing else changes.
- **A target overlaps another Device's binding or another pending move:**
  `Overlaps=True`, and nothing is blocked.
- **An advisory inventory source imports the same differing location twice:**
  One pending move exists.
- **The move controller is stopped:** Moves stay `Pending`; bindings,
  capacity and allocation are unaffected.

## Downstream effects

- **A server is moved within its location while unallocated:** Its capacity
  reports `MovedSinceCommissioning`, is not a candidate, and is allocated again
  after commissioning at the new placement, with the same reservation.
- **Network attachment for a Device whose binding changed since its last
  commissioning:** Refused, including when its old cables are still recorded.
- **A move between sites with an operation in flight:** The operation
  finishes at the site that admitted it; the next operation goes to the new
  site; no operation runs at both.
- **A server is moved to a storage facility:** `Placed=False`, `NotRacked`.
- **A move to a facility in another location:** `InOtherLocation`; after
  staff change `locationRef` while disabled, the capacity is placed again.
- **A binding change under an allocation:** The capacity reports
  `MovedWhileAllocated`, the Machine stays bound and unchanged, and after
  release the capacity needs commissioning again.
- **The allocator commits while the capacity controller has not yet seen a
  move:** The allocator reads the binding itself and does not commit on a
  stale `Placed`.
- **Binding changes that move an enabled, allocated, cross-location or
  cross-site Device:** Admission returns the matching warning.

## Devices and planned hardware

- **A planned Device records an identity, BMC endpoint or interfaces:**
  Refused.
- **The identity is set without the move to `Active`:** Refused.
- **A planned Device's model is changed:** Accepted. After it is `Active`,
  refused.
- **A planned Device is deleted:** Accepted. Deleting an active Device that is
  not retired is still refused.
- **Registration while planned-Device capacity exists:** Not blocked.
- **A Machine requests a reserved planned server:** It is accepted, claims
  quota, reports `AwaitingDelivery`, and is never bound or ready.
- **The server arrives with a mistyped serial:** `Delivered` stays false with
  `IdentityUnconfirmed`; the identity can be corrected while discovery has
  never matched it and the capacity is disabled; after the first match it
  cannot.
- **The server arrives and matches:** After the move is completed,
  commissioning passes and the capacity is enabled, the waiting Machine binds
  it, and the reservation was never rewritten.
- **The UUID completer runs on an active Device:** It still adds a missing
  system UUID.
- **A second capacity names the same Device:** Refused.

## Conversion

- **Devices with a reported placement, and with only a claim:** Each gets a
  binding from the report, or from the claim, with the matching evidence.
- **A reported position that is not a whole number:** The binding uses
  `RackMembership`.
- **A claim with no Device and planned capacity on it:** A planned Device and a
  pending move are created, and the capacity names the new Device.
- **Allocated and adopted servers:** Untouched; their allocations record the
  binding generation, and they stay bound and prepared.
- **The conversion stops partway and runs again:** It completes without
  duplicating any record.
- **Rollback:** The previous release with the saved claims restores the claim
  model.
