# Acceptance tests

Required validation for the [device placement enhancement](README.md). Run
them against a real API server with the registration webhook and the
placement and capacity controllers. No implementation tests exist yet.

The end-to-end scenario moves a reserved server between two racks of one
location, then delivers a planned server to a waiting Machine. Tests restart
the placement controller at each step and run competing writers to verify that
a Device never has two active bindings.

## Bindings and phases

- **A binding is created without a confirmation:** It is `Planned`, and the
  Device's active binding is unchanged.
- **A planned binding is confirmed:** It becomes `Active`, and the Device's
  previous active binding becomes `Ended` first.
- **A binding is created already confirmed:** It becomes `Active` when its
  confirmation is the Device's latest.
- **The controller stops between ending the old binding and activating the
  new one:** After restart the new binding is `Active`, and at no point were
  two bindings `Active`.
- **Two confirmations share an observation time:** Neither is `Active`, the
  Device's location is unknown, and a later confirmation of either resolves
  it.
- **A binding's status is behind its generation:** Readers treat the Device's
  location as unknown.
- **A binding's Device is deleted:** The binding is `Ended` and reports
  `DeviceNotFound`.
- **Two bindings overlap in one rack:** Both report `Conflict=True`, and
  neither is blocked.

## Admission

- **A confirmation is set with a future time:** Refused.
- **A confirmation, `deviceRef` or `placement` is changed or cleared:**
  Refused.
- **A caller without the confirm permission sets a confirmation:** Refused,
  on create and on update. The same caller can create unconfirmed bindings.
- **An active binding of a non-retired Device is deleted:** Refused. Planned
  and ended bindings can be deleted.
- **A rack-unit binding's height differs from the Device's model:** Refused.
- **Any identity but the placement controller writes binding status:**
  Refused.

## Devices

- **A planned Device records a BMC endpoint or interfaces:** Refused.
- **A planned Device's identity is set with the move to `Active`:** Accepted
  once. Any later change to the identity is refused.
- **An identity is set on a Device that is not planned, or without the move to
  `Active`:** Refused.

## Capacity

- **A second capacity names the same Device:** Refused, because the name is
  taken.
- **Capacity of a planned Device:** `Delivered=False`, `AwaitingDelivery`; it
  cannot leave `Disabled`, is not supply, and is never an allocation
  candidate.
- **Capacity whose Device has no active binding, or one outside its
  location:** `Placed=False`; it cannot leave `Disabled` and is not supply.
- **A move within the location while unallocated:** `Placed` stays true, the
  reservation is unchanged, and the capacity is allocated after staff enable
  it.
- **A move confirmed while an allocation holds the server:** The capacity
  reports `MovedWhileAssigned`, the Machine stays bound and unchanged, and
  after release `Placed` is assessed normally.
- **A move to another location:** `OutsideLocation`; deleting the capacity is
  refused while an allocation holds it.

## Planned hardware

- **A Machine requests a reserved planned server:** It is accepted, claims
  quota, reports `AwaitingDelivery`, and is never bound or ready.
- **The server arrives:** After its identity is set, its binding confirmed,
  commissioning passed and capacity enabled, the waiting Machine binds it, and
  the reservation was never rewritten.
- **The reservation is cleared before delivery:** The waiting Machine reports
  that access is not granted and is not deleted.

## Inventory source

- **An import of a planned source device with no serial:** It creates a
  planned Device and an unconfirmed binding, and no capacity.
- **A location change in the source:** It creates a new unconfirmed binding
  and leaves the current one active.
- **The source writes a confirmation:** Refused, until the confirmation
  decision allows it.
