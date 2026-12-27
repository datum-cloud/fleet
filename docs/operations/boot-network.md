# Boot network: boot addresses and DHCP reservations

A server that network-boots needs a provisioning address while Fleet installs
or wipes it, and none afterwards. Fleet claims that address from IPAM for each
installation and wipe, and carries it in the operation. The boot NIC comes from
Device inventory. At a site whose DHCP Fleet synchronizes, the site publishes a
reservation for that NIC and address only while the operation's network boot
is admitted, and DHCP reports what it applied. Those reports are the evidence
that the boot was reachable and that the reservation was later withdrawn.

DHCP does not run at the site. Each site's Kea instances and their
synchronizers run in a central cluster, reached by the site's relays over the
site's WAN link, and firmware boots over UEFI HTTP boot, never TFTP.

This page describes the implemented contract. The design is the [server
networking enhancement][server-networking], which replaces the enrollment values
of the [boot network enhancement](../enhancements/boot-network/README.md). What
is still proposed is listed under [Implemented versus
proposed](#implemented-versus-proposed).

## Two kinds of address

| | Address | Belongs to | Lifetime | Owner |
| --- | --- | --- | --- | --- |
| Physical | BMC endpoint | Physical asset | The hardware's life | Networking/IPAM (out-of-band) |
| | Boot address | One installation or wipe | Until no DHCP instance can still serve it | IPAM assigns; Fleet claims and publishes |
| | Underlay (loopback, routing peers) | Physical host on the fabric | The host's life on the site | Galactic and IPAM |
| Consumer | Machine interfaces (`Machine.spec.networkInterfaces`) | Allocation | Allocation to release | Networking/IPAM, through the Machine |

A boot address must not be a consumer address. A site whose firmware boots on
the same untagged network and address as the running OS cannot withdraw one
without the other, and needs a dedicated provisioning network on the boot NIC.

## Boot address claims

When the allocator is configured with a provisioning IPAM class, each requester
claims a boot address before it creates its operation. The multi-plane
composition takes the class from its `BootAddressClass` setting. The lab leaves
it empty in its default, static DHCP mode and sets it only in its synchronized
DHCP mode. Each requester is:

- the Metal provider, for a `DeviceInstallation`; and
- the release controller, for a `DeviceWipe`.

The claim is an IPAM `IPClaim` in the provider project named
`<operation>-boot`, labeled with the allocation, the operation and the
operation kind, and scoped to the site's location. It asks for one IPv4 host
address and `reclaimPolicy: Delete`.
IPAM binds it when it is created. The requester copies a typed reference to
the claim, its API group, kind and name, and the address into the operation's
`spec.bootNetwork`. The spec holds no UID:

```yaml
spec:
  bootInterface: primary
  bootNetwork:
    addressClaim:
      apiGroup: ipam.miloapis.com
      kind: IPClaim
      name: alloc-3b9d61c2-install-1-boot
    address: 198.51.100.10
```

Admission picks its check by the claim's API group and kind. IPAM's `IPClaim`
is the only kind with a check by default. A claim of any other kind can never
be checked, so the operation fails at once with `UnsupportedBootAddressClaim`,
naming the kind, and is never retried.

For an `IPClaim`, admission fails the operation with
`BootAddressClaimMismatch` unless that claim is the operation's own, by name
and labels, exists, is `Bound`, holds that address, and was created no later
than the operation. The requester always creates the claim first, so a claim
deleted and recreated under the name after the operation is refused even if
it holds the same address. Only a claim that cannot be read leaves the
operation `Pending` with `BootAddressUnavailable`; see [IPAM's claim
contract](#ipams-claim-contract). Admission refuses the operation with
`BootInterfaceUnknown` unless the Device records the boot interface with a
MAC. The admission snapshot records that MAC.

Each requester deletes only its own kind's claims, during release:

- a claim whose operation ended; and
- every remaining claim once the allocation is released.

A claim whose operation does not exist yet stays, so a requester that crashed
between the claim and the operation still finds it.

The IPAM permissions are in their own roles, in
`config/components/boot-addresses`, which no overlay includes. The
`boot-address-requester` role grants `create`, `get`, `list` and `delete` on
`ipclaims` and `get` and `list` on `ipallocations`, and the `boot-address-checker` role grants `get`. An environment
that enables boot addresses includes that component and binds the requester
role to the installation and wipe requesters and the checker role to the
coordinator. The device operations roles every environment applies grant no
IPAM permission.

### IPAM's claim contract

Fleet follows the contract IPAM implements, not only its documentation:

- IPAM binds a claim, or refuses it, in the create response. A second create
  under the same name is a `409 Conflict` with a `ClaimExists` cause, so the
  requester reads the existing claim instead.
- A full pool is a `507` with an `Exhausted` cause and, when one pool ran out,
  its name. The requester reports `IPAM has no free provisioning address` and
  creates no operation. A `400` refusal, such as an unknown class, is reported
  as `IPAM refused the boot address claim` with IPAM's message, and also
  creates no operation. Neither leaves a claim.
- IPAM rewrites the claim's class and family to the resolved class, keeps its
  labels, and stamps its owner as the provider project. Fleet reads only the
  labels and the bound address.
- Fleet uses a claim only if IPAM stored it with reclaim policy `Delete`,
  which overrides the class's. A retaining claim, or a `409` such as
  `AllocationRetained`, is refused: its address would outlive the claim.
- A delete releases the address and removes the claim and its allocation in
  one transaction. IPAM ignores delete preconditions, so the claim's name and
  labels are the guard. A release counts only when a read finds the claim gone
  and no `IPAllocation` names it; because the claim deletes its allocation, a
  claim found gone after a lost delete response was released. A failed delete
  leaves the claim and its address held until a later call.
- A claim read at admission that fails for any reason but its absence leaves
  the operation `Pending` with `BootAddressUnavailable`, never admitted, and
  the coordinator checks it again. This holds for every creator: a staff
  operation waits the same way and is cancelled only by staff expiry, so a
  brief IPAM outage fails no installation or wipe. A missing, rebound or
  recreated claim fails the operation with `BootAddressClaimMismatch`.

### The address source seam

Each requester reaches its boot address through one source with five steps:
attach the boot NIC to the boot network, claim the address, release the
address, detach the boot NIC, and list an allocation's claims. The requester
attaches, waits until the boot NIC is on the boot network, then claims the
address and creates the operation. At release it releases the address, then
detaches the boot NIC, under the rules above, and a claim counts as gone only
when both are verified. IPAM's claimer is the default source. Its attach and
detach steps do nothing, because today's sites attach boot NICs to the
provisioning network themselves.

Admission is the second seam: one check per claim kind. A new source brings a
new claim kind and its check. The coordinator must gain the check before any
requester uses the new source, or it fails the new kind's operations with
`UnsupportedBootAddressClaim`.

Switching a requester to another source changes only where new claims go.
Each claim an operation already holds is released, listed and verified
through the source of its own claim kind: the configured source, the sources
it replaced, which stay configured as previous sources until no operation
names their kind, and IPAM's claimer, which always takes part as the default.
An IPAM claim made before the switch is still released only once IPAM's
claim is gone and no `IPAllocation` names it, and release does not finish
while it remains. Each source touches only its own kind's claims. A provider
API that does not serve IPAM's kinds, as its API reports when asked for
them, has no IPAM claims, so the default claimer has nothing to release
there. A failed or partial discovery is not that answer and keeps the
release open, and a source someone configured, current or previous, still
reports every error.

### The NSO boot attachment source

A second source attaches the boot NIC through NSO and takes the address from
NSO. It is off by default, and no deployment wires it on purpose: nothing
configures it, the coordinator has no check for its claim kind unless one is
registered, and the synchronized lab keeps IPAM's claimer. The check refuses
to be made for an admission reader that cannot read NSO's claims, which
would otherwise leave every operation `Pending`. The source is tested only
against NSO's real types with a test realizer that stands in for the NSO
behavior below.

For each installation and wipe, the requester creates one NSO
`NetworkInterfaceClaim` named `<operation>-boot`, in the namespace Fleet
controls in the provider's NSO API, on a boot network the provider owns. The
claim uses the `Physical` attachment mode, names the boot NIC's MAC and the
switch and port from inventory's cable records, and carries the allocation,
operation and operation kind labels. The requester waits until NSO reports
the claim `Programmed`, then reads the claim's IPv4 address and copies a
reference to the claim, kind `networking.datumapis.com/NetworkInterfaceClaim`,
and the address into the operation. While NSO cannot be read or has not
programmed the port, no address is read and no operation is created. When
NSO reports that IPAM refused the address, such as a full pool, the requester
reports it as for an IPAM claim and creates no operation. A failure NSO does
not classify and retries itself, `AllocationFailed`, keeps the request
waiting with NSO's reason and message.

Admission checks the claim with the same rules as an IPAM claim: the
operation's own name and labels, created no later than the operation, not
being deleted, `Programmed` on the boot network, and holding exactly the
address. An unreadable claim leaves the operation `Pending` with
`BootAddressUnavailable`; any other problem fails it with
`BootAddressClaimMismatch`.

Release follows the same rules as for an IPAM claim. An operation that failed
after it was admitted, without proof that nothing ran, keeps its claim until a
later operation on the Device succeeds, because a DHCP instance may still
serve its reservation. The requester deletes the claim. The release counts only once a read
finds NSO's claim gone and IPAM holds no allocation for the address NSO
claimed for it. NSO may remove its claim before IPAM removes that address, so
the release is checked from the allocation's own record rather than from the
claims that remain. The record is only for a source whose address can outlive
its claim, such as NSO's. IPAM removes a claim and its address together, so
IPAM's claims are never recorded and are verified from the claims that
remain, as before. Before it creates an NSO boot claim, the requester records
the operation's kind and name and the claim's kind and name in the
allocation's status, and it removes the record only once the claim's release
is verified. Every release pass removes the entries it verified, including
the hand-over step, so entries do not wait for the final release. An entry
with neither a claim nor an operation, such as one whose attach failed before
any claim was made, is only read, never deleted: it is removed once its claim
is still absent and IPAM holds nothing for its address, and a claim its
requester has made by then is kept, with its entry. The record holds
at most 64 claims. When it is full, the next installation or wipe is refused
with `ErrBootClaimsFull` and makes no claim, until earlier entries are
verified released; no entry is ever dropped or overwritten first. The check
therefore still runs after the claim is gone and for an operation that was
never created. While
an allocation is active, a hand-over step
releases the claims of ended operations under the same rules, so NSO
can hand a shared boot NIC to the customer.

A requester makes a boot attachment claim only for an operation custody can
admit next: while custody holds the Device for that allocation and runs no
other operation. Otherwise the requester waits with `ErrBootNICBusy`
and claims nothing, so a queued reinstall or wipe never moves the port while
another operation owns the server.

Fleet writes only claims and never a switch port. Fleet's own guarantees are
the order of release, which closes the `Network` gate after the customer's
claims are gone and before it creates the wipe and its boot attachment
claim. That
a port is on the boot network only while a boot attachment claim names it,
that the customer's claims for it stay unprogrammed meanwhile, and that NSO
moves the port to the customer's networks in one step are assumption 4
below, proven only against the test realizer.

The allocator has a check that reports whether a boot attachment claim of
any known source holds a boot NIC that also carries the Machine's networks,
and the `NetworkReady=False` condition for it, with reason
`BootNetworkAttached`.
Nothing calls it yet: the Machine's customer network attachment must call it
and the hand-over step once it lands. The tests stand in for that
attachment's claims.

#### Assumed NSO contract

The source relies on NSO behavior that NSO does not have yet. Tenant
isolation rests on assumptions 3 and 4: Fleet checks the network, mode,
labels, Device incarnation and cable record, but cannot isolate one
server's boot traffic from another's. Enabling the source needs NSO's
isolation proven first. Fleet keeps the
list in one place in its code:

1. A `Physical` attachment mode for an interface with no node, container or
   hypervisor.
2. The attachment point as claim annotations:
   `networking.datumapis.com/attachment-mac`,
   `networking.datumapis.com/attachment-switch` and
   `networking.datumapis.com/attachment-port`. Customer claims for a physical
   server carry them too.
3. A provider-owned boot network, addressed at each site from the
   provisioning class, untagged on an attached port and isolated between
   servers.
4. Port membership derived from claims, as above, with `Programmed` on a boot
   attachment claim meaning its port is on the boot network.
5. The provisioning address as the claim's IPv4 interface address.
6. A `Physical` claim kept until its port left the claim's network, then its
   addresses released.
7. NSO's IPAM claim for that address made under one of two names in the
   project's IPAM namespace: `<claim>-f-ipv4`, or the same suffixed with
   `-l` and eight hex digits of a hash of the location. This mirrors NSO's
   code today, not a documented contract. NSO labels neither, so Fleet
   checks both names.

## Enrollment

The site enrollment (`FLEET_REDFISH_ENROLLMENT`) is the explicit mapping of the
Devices a Redfish site serves. It sets the site's DHCP mode, the DHCP
instances a synced site expects and, per target, the BMC endpoint, the Redfish
System, the disk size and the console capture:

```json
{
  "dhcp": "synced",
  "dhcpInstances": ["fleet-site-dhcp-0", "fleet-site-dhcp-1"],
  "targets": [{
    "device": "default/server-example-001",
    "endpoint": "https://192.0.2.20:443",
    "systemID": "Self",
    "systemUUID": "00000000-0000-4000-8000-000000000001",
    "diskBytes": 960197124096,
    "console": "example-01.log"
  }]
}
```

- **`device`** is the Device's `<namespace>/<name>` in the provider project.
- **`endpoint`** is per target. Physical BMCs each expose one System, often with
  the same Id (`Self`), so a System is identified by its endpoint plus Id, and by
  its UUID.
- **`dhcp: static`** means the site's DHCP is configured independently of Fleet.
  The site refuses an operation with a boot address
  (`BootNetworkUnsupported`). The Redfish lab uses this mode: its dnsmasq hands
  out fixed leases. The simulator and local VM sites refuse a boot address too.
- **`dhcp: synced`** means Fleet publishes reservations. The site refuses a
  network boot without a boot address (`BootNetworkRequired`).
- **`dhcpInstances`** is the expected set: every DHCP instance that may serve
  the site's reservations, by the stable name it reports under (the
  StatefulSet's Pod names). It is required, non-empty and without duplicates
  when `dhcp` is `synced`, and must be absent when it is `static`. The feed
  serves only these instances and takes reports only from them, and
  withdrawal is proven only when every one of them reported it. The workers
  and the feed read the same enrollment.

The enrollment names no MAC and no address. Before it sends anything, the site
worker checks the BMC endpoint and system UUID against the admitted snapshot.

## Reservation lifecycle

At a synchronized site, the site serves a reservation feed derived only from
the site store. A boot admission publishes the snapshot's boot MAC at the
operation's boot address while it:

- is at the Device's stored fence, so a superseded operation holds none;
- has a window that has not expired; and
- has not been closed.

The worker journals a `boot-reservation` step before it stores the admission,
so a resumed worker observes a published reservation instead of
publishing it again.

The worker gates its effects on reports:

Only reports from expected instances count.

1. **Before powering on for a network boot** it waits, with no effect, until
   some expected instance reports a feed that serves the boot NIC at the exact
   address, accepted after this operation's boot admission was created. If the
   boot window expires first, the operation ends `Failed`.
2. **Before reporting success** it waits, for up to ten minutes, until some
   expected instance served the reservation during this operation, and every
   expected instance's latest report is of a feed issued after the admission
   was published that serves no MAC or address the site ever published for
   the Device. An admission is published when the worker reads its clock
   after storing it, before the network boot. Past ten minutes the operation ends `Failed`.

Every feed carries the time the feed server issued it. While the admission is
open, every feed issued after it was published carries the reservation, so a
report of a later feed without it proves the instance dropped it, and every
later feed lacks it too. An instance that fetched a feed with the reservation
and stopped before reporting still has a latest report that is older than the
admission or serves the reservation, so the withdrawal is not proven. Neither is it for
an expected instance that never reported. Issue times are the feed's clock and
publication times the worker's, so both must read the same clock. They do:
the feed and the workers run in the one site process.

An expected instance whose applied feed does not change still reports it
again, with the issue time of its latest fetch, once every refresh interval
(30 seconds by default, `fleet-dhcp-sync -refresh`). So an instance that
never fetched the reservation, because it restarted or a fetch failed while
the admission was open, still proves the withdrawal once it reports a feed
issued after publication. The retained log grows by about one line per
instance per refresh interval, plus one per changed revision.

### Retiring a DHCP instance

Removing an instance from the expected set is the only way to stop waiting for
it. To retire one on purpose:

1. make sure it no longer answers, then scale the StatefulSet down. A
   StatefulSet removes its highest ordinals first, so the instances left are
   the lowest ones;
2. shrink `dhcpInstances` to match the Pods that remain; and
3. restart the site's workers and its feed, so both read the new set.

The feed then refuses the removed instance: a later report from it is
rejected and not retained as a report. Removing a name does not stop its
replica, and one still running behind the load balancer could keep serving
its last reservations. So the feed records each refused contact from a
synchronizer holding the site's token, at most once per instance name every
30 seconds, and the withdrawal proof refuses to pass while any contact was
recorded after the operation's admission was published. It also waits at least
45 seconds after that, so the rate limit cannot hide a replica that is still
polling. Stopping an instance before removing it is therefore enforced for any
instance whose synchronizer still runs: its operations stay unknown until it
stops, and later operations pass.

**Known limit:** the feed cannot see Pods, so a replica whose synchronizer
stopped while its Kea keeps serving is not detected. Making sure Kea no longer
answers before removing its name still rests on the operator.

These gates do not depend on where Kea runs. The feed comes only from the
site's admitted operations at the Device's stored fence, and every report
names its instance and the exact feed it applied. A WAN outage between the
site and the central cluster makes the instances silent: an operation waiting
to power on does not, and one waiting for withdrawal stays unknown until every
expected instance reports it withdrawn, or the set shrinks.
An instance that cannot reach the feed keeps its last applied reservations,
each until it expires. Its last report can then name a reservation it already
dropped. That report never proves a withdrawal: only a report of a later feed
does.

## Feed and reports

The site's `dhcp-feed` role (`fleet-multiplane dhcp-feed -sync-token-file …
-tls-cert … -tls-key …`) listens with TLS on `:8081`, never on the
firmware-facing boot listener. It reads the
site store read-only and writes only `dhcp-applied.log` in the boot-evidence
directory. It reads the expected set from the site's synced enrollment, and
refuses to start without one. Every request needs `Authorization: Bearer
<token>`; the token is at least 32 characters.

- `GET /dhcp/v1/reservations` needs `X-Fleet-DHCP-Instance: <name>` naming an
  expected instance; otherwise it is refused with `403`, nothing is served and
  the contact is recorded (see [Retiring a DHCP instance](#retiring-a-dhcp-instance)).
  It returns the canonical feed:
  `{"revision": "<sha256>", "reservations": [{"mac", "address", "expires"}],
  "issued": "<UTC time>"}`. An address is one host address with no prefix.
  Reservations are sorted by MAC; the revision is the SHA-256 of their
  canonical JSON, so a feed is self-verifying. `issued` is the feed server's
  clock, to the second, read before it read the reservations. It is not part
  of the revision.
- `POST /dhcp/v1/applied` takes `{"instance": "<name>", "feed": <feed>}`, with
  the feed exactly as it was served. The feed must be canonical with a
  matching revision, and the instance must be expected; anything else is
  rejected and not retained as a report. The feed remembers, in memory, the
  last 32 feeds it served to each instance, and refuses with `409` a report
  whose issue time and revision match none of them, so a report's issue time
  is always one the feed gave. After the feed restarts, reports are refused
  until the instance fetches again, which its synchronizer does on its next
  cycle before it reports again. A report from an instance outside
  the set is recorded as a refused contact. An accepted report is synced to
  disk before `204`.

The retained log holds MACs, addresses, revisions, issue times, instance
names and refused contacts: `{"at", "instance", "rejected": true}`, synced
before the `403`, with an empty instance when the request named none. A
refused contact is never evidence that a reservation was served or withdrawn;
it only blocks the proof. A request without the site's token is never
recorded, and a contact that cannot be recorded is still refused. It holds no token, receipt or boot capability. An unreadable line is
treated as corruption, never as evidence. A report retained before feeds
carried an issue time counts as issued at the zero time, so it can never prove
a withdrawal. A record left by the removed retirement command is ignored.

## Kea synchronizer

`fleet-dhcp-sync` (in the manager image) runs beside one Kea DHCPv4 instance,
with a stable instance name such as a StatefulSet pod name, which it sends on
every feed request and report. `-ca-file` names
the CA bundle the feed's certificate must chain to. Kea 2.6 accepts a control
socket only under `/var/run/kea`, which is the synchronizer's default. Each
cycle it:

1. fetches and verifies the feed over HTTPS, with the token read from
   `-token-file` for that request, so a rotated token needs no restart here;
2. asks Kea which revision it serves, with `server-tag-get`;
3. leaves out each expired reservation. When what remains changed or is not the
   revision Kea named, adds each reservation to the one base subnet that
   contains its address, sends `config-set` over Kea's control socket, and asks
   for the revision again;
4. reports the feed, unchanged, only when Kea accepted all of it and named its
   revision in this cycle: at once when the revision changed, and otherwise
   again once the refresh interval has passed since its last report. A refused
   report is sent again on a later cycle.

Polling every five seconds (`-interval`) is a deliberate exception to Fleet's
preference for watches. The feed is a plain HTTPS request to the site and Kea is
not a cluster object, so there is nothing to watch. Expiry also needs a regular
cycle that does not depend on the feed.

The base configuration supplies each subnet's prefix, gateway (`routers`) and
boot options. A reservation that no base subnet contains, or that two contain,
fails the cycle; it is never dropped. A restarted Kea loses its reservations
and answers no server until the next cycle re-applies them. To remove an
instance, see [Retiring a DHCP instance](#retiring-a-dhcp-instance).

### How the synchronizer knows what Kea serves

The synchronizer puts the revision of the reservations into Kea's `server-tag`
and reads it back every cycle. A Kea that restarted, or whose configuration
file something else reloaded, no longer names that revision. The reservations
are then applied again, and nothing is reported until Kea names it. A Kea that
names none, for example because it does not know the command, is applied again
every cycle and never reported. Kea's PID would not show a restart: as the main
process of a container, Kea always has the same one.

`server-tag-get` returns only this value, and Kea 2.2, 2.6 and 3.0 all have it.
`status-get` carries nothing the synchronizer can set, `config-get` returns the
whole configuration, and `config-hash-get` is missing from the Kea 2.2 that the
Redfish lab runs.

Kea otherwise uses `server-tag` only to choose what it loads from a
configuration database. A base configuration that sets `server-tag` is refused,
so its value is never replaced.

**Known limit:** a change sent to Kea's control socket by something else is not
noticed if it keeps the `server-tag`. Only the synchronizer should configure
its Kea.

### Addresses a reservation may use

Each base subnet must list the address ranges that reservations may use, in its
`user-context`:

```json
{
  "subnet": "198.51.100.0/24",
  "user-context": {"fleet-reservation-ranges": ["198.51.100.100-198.51.100.199"]}
}
```

Each entry is `first-last`, both included. This is not Kea's own `pools`, which
the base configuration must not have: Kea gives an address from its pools to
any client. Kea ignores the `user-context`.

**Breaking change:** a base subnet without this list accepts no reservation.
Add the list before you update the synchronizer: an older synchronizer ignores
it. Without the list, the updated one refuses every feed with a reservation in
that subnet, and logs an error that names the subnet and the missing list. An
empty feed still applies.

**Breaking change:** a base configuration that sets its own `server-tag` is
refused, with or without reservations in the feed. Remove it before you update
the synchronizer. Until then the updated one can neither add nor remove
anything: reservations an older one left in Kea stay, past their expiry, until
you remove the `server-tag` or restart Kea. Each cycle logs an error that names
the `server-tag`, and nothing is reported.

A reservation is also refused, even inside a listed range, when its address
is:

- the subnet's network or broadcast address;
- the address of a fixed host in any `reservations` list of the base
  configuration;
- a gateway (`routers`) or a relay address;
- a `next-server`, a `dhcp-server-identifier`, an address Kea is told to listen
  on, or an address of the synchronizer's own network namespace, which it
  shares with Kea.

One refused reservation refuses the whole feed: nothing from that feed is
applied or reported, and the last accepted reservations stay until each
expires.

### Expiry, restarts and clocks

- **Expiry.** Every cycle drops each reservation whose time has run out, also
  while the feed is unreachable or refused. The drop normally comes within one
  poll interval (5 seconds by default). At worst, a reservation ends just after
  a cycle checked it. The drop then waits for that cycle's report (up to 15
  seconds), the poll interval, and the next feed request (up to 15 seconds):
  36 seconds, with one for rounding. Every Kea command in between adds its own
  time, at most 35 seconds each: normally up to three in a cycle, and up to
  seven in one in which Kea refuses configurations. While Kea's control socket does not answer,
  nothing can be dropped, and each cycle logs the failure.
- **After the base changed.** An edit of the base configuration normally takes
  effect only when the reservations change, or when Kea or the synchronizer
  restarts. When a drop is then due with no feed to apply, or Kea refuses a new
  feed, each remaining reservation that the edited base refuses is dropped, and
  the others stay, so one refusal does not cut off another server's boot. An
  unreadable range refuses every reservation in its subnet. None of these drops
  is reported by itself.
- **When the edited base is unusable.** If the base cannot be read or parsed, or
  Kea refuses it, the remaining reservations stay on the last base Kea accepted,
  each until it expires. They all go only when Kea refuses them there too.
  Reservations served on the older base are still reported, since Kea does serve
  them. A server can then still get the old gateway and boot options, until the
  base is corrected. While Kea runs an older base, every cycle logs an error
  that says so. A corrected base is applied in the next cycle, even when the
  reservations are the same.
- **Conflicts only Kea sees.** Some edits pass the synchronizer's checks and are
  refused by Kea, for example a fixed host with the MAC of a held reservation at
  another address in the same subnet. The reservation then stays and the edit
  waits, with the same error in the log, until the reservation has ended or the
  base is changed again.
- **Reports.** A drop is not reported by itself, because a report must echo a
  feed the site served. The instance reports the next feed it fetches and
  applies whole. If a fetched feed still carries a reservation whose time has
  run out, the rest is applied and the feed is not reported, since the report
  would claim the expired one is served. The site leaves it out within about a
  second, so one such warning right at an expiry is normal.
- **Synchronizer restart.** A new synchronizer does not know when the
  reservations already in Kea expire. If its first cycle gets no feed it can
  apply, it removes them all and reports nothing. A boot in progress may then
  get no answer until the feed returns. That is the safe side: the alternative
  is to serve reservations with no known end. The removal needs a base
  configuration that the synchronizer can read and Kea accepts. Without one,
  the reservations stay in Kea with no known end: each cycle tries again and
  logs the failure, until the base is corrected or Kea restarts.
- **Failed changes.** When a `config-set` fails or its answer is lost, Kea may
  have taken it, or may have stopped listening while it still names the old
  revision. So the synchronizer applies again, even an unchanged set, before it
  reports anything. It tries the remaining reservations twice, and then on the
  last base Kea accepted, before it drops them all.
- **Clock.** The date on the synchronizer's host does not matter. Each feed
  carries the site's clock as `issued`, so a reservation has `expires` less
  `issued` left, counted on the host's monotonic clock from when the request
  for that feed began. That clock stands still while a host is suspended.
- **Old feeds.** A feed issued before the last one is refused, and a feed that
  is late or repeated never extends a reservation it already carried. A new
  synchronizer has seen no feed, so it cannot tell that its first one is old;
  the feed's TLS certificate is what vouches for that one. If the site's clock
  is set back, its feeds are refused until it passes the last issue time again.
  Restart the synchronizer to accept them sooner.

**Known limit:** dropping a reservation, for expiry or withdrawal, does not end
a lease Kea already gave. The client may use the address until that lease ends,
up to the base configuration's `valid-lifetime` (600 seconds in the example)
after the drop. A withdrawal report therefore proves that Kea reserves the
address no more, not that no machine uses it. Keep `valid-lifetime` as short as
the slowest network boot allows.

## DHCP service

Two Kustomize components deploy a synchronized site's DHCP service, to two
places:

| Component | Object | What it runs |
| --- | --- | --- |
| `config/site/dhcp/feed`, in the site process | flags and a port on the `site` container of `fleet-site` | The feed, served from the same in-memory store the workers admit boots in. It appends reports beside the boot evidence, in a scratch volume that lasts as long as the Pod. It reads the enrollment from the `fleet-site-redfish-enrollment` ConfigMap, which the environment supplies with the same enrollment its workers get |
| | `fleet-site-dhcp-feed` Service | The feed on `:8081`, over TLS only. The environment exposes it to the central cluster |
| `config/site/dhcp/component`, in a central cluster, once per site | `fleet-site-dhcp` StatefulSet | At least two Pods without host networking, with stable names, so a replaced Pod keeps its instance name and its last report. Each runs ISC's Kea DHCPv4 image, pinned by digest, answering relayed requests on a UDP socket, and the synchronizer, sharing Kea's control socket on an `emptyDir` that Kea's command makes `0750`, as Kea 2.6 requires. The Pod name is the instance name |
| | `fleet-site-dhcp` Service | One load-balancer address on UDP 67 in front of every instance, with local traffic policy and client-IP affinity. The site's relays forward to it |
| | `fleet-site-dhcp` PodDisruptionBudget | One instance down at a time |

Any instance may answer a request. Each applies the same feed through its own
synchronizer and reports under its own name, so the power-on gate needs one
expected instance serving and the withdrawal gate needs every expected
instance. An instance that has not applied a reservation yet stays silent,
because Kea is not authoritative, and the firmware retries. Client-IP affinity
sends all of one relay's traffic to one instance, so the replicas give
availability, not load sharing per relay, and a relay's retries keep reaching
that instance until its synchronizer applies the reservation, within one poll.

Kea answers each relayed request at the relay address the request carries, on
UDP 67. Its reply leaves through the cluster's egress, which is not always the
load-balancer address the relay forwarded to, so the cluster must route to
every relay address and each relay must accept replies from the cluster's
egress address. Every boot at the site then depends on the central cluster and
the site's WAN link.

The environment supplies, never in Git:

- the `fleet-site-dhcp-sync` Secret in both places, with the synchronizer
  token under `token`;
- the `fleet-site-dhcp-feed-tls` Secret, with `tls.crt` and `tls.key` for the
  feed's name beside the boot service, and the issuing `ca.crt` in both places;
- the `fleet-site-dhcp-base` ConfigMap from network operations, with
  `kea-dhcp4.conf`; and
- the `FLEET_SITE_IMAGE`, `FLEET_DHCP_SYNC_IMAGE` and `FLEET_DHCP_FEED_URL`
  substitutions.

The base configuration names the site's provisioning subnet and gateway, the
relay addresses Kea accepts, and the boot options. Kea answers only relayed
requests, so the subnet's relay filter is what limits it to the site's relays.
It has no pools, so Kea answers only reserved MACs, and it must list the
[addresses a reservation may use](#addresses-a-reservation-may-use). Its control
socket is the synchronizer's. It sets no TFTP server: firmware in the HTTP boot vendor
class gets the boot service's loader URL.

Both Secrets are required: without them the boot Pod, and so the boot service,
does not start. The feed loads its certificate and token, and the synchronizer its CA,
once, so rotating the certificate or the token takes a restart of the site Pod,
and rotating the CA a restart of the Kea Pods. The synchronizer reads a changed
token from its file without a restart. The two sides must hold the same token,
so requests fail while they differ.
`config/site/dhcp/example` renders the component with a synthetic base
configuration, and `hack/validate-site-dhcp-render.sh` checks that render in
CI. ISC builds the Kea image for `linux/amd64` only.

Synchronized DHCP is off by default. Outside the opt-in roots below, no
overlay or site base includes either component, a site enrollment must name
its `dhcp` mode, and the feed refuses to start for a `static` enrollment. It
also refuses to start unless the site's delivery declaration, which it reads
from the `fleet-site-delivery` ConfigMap at start, offers network boot. No
packaged root declares any method, so a site offers nothing until its
environment declares one. A site that declares only virtual media never
starts the feed, and admission refuses every network boot there, including
wipes and commissionings. Including the DHCP component is itself a site's
choice of network boot: without a feed, its Kea instances hold no
reservation and answer no server. A site that stops declaring network boot
admits no new network boot, while the operations already admitted finish,
so a running feed keeps serving them until its next restart. In CI,
`hack/validate-network-boot-inactive.sh` renders every kustomization root under
`config/`. It checks that only the DHCP components, their example and the
Redfish lab's synchronized mode render a Kea server, the synchronizer, the
feed, a UDP 67 listener, or a synced enrollment or lab switch, that only the
boot address roles grant IPAM permissions, and that no root declares
delivery methods.

## Network operations requirements

Fleet configures no switch, router or relay. A synchronized site needs:

1. A provisioning VLAN, untagged on each server's boot NIC port.
2. A private VLAN or equivalent on the provisioning VLAN only, so a server
   reaches only the gateway there. Customer VLANs on the same port keep normal
   forwarding.
3. Spanning tree edge mode on server ports.
4. LACP fallback to an individual port where the boot NIC is a bond member,
   with a fallback timeout below the DHCP timeout of every qualified firmware.
5. On the provisioning subnet's gateway, a DHCP relay to the instances'
   load-balancer address in the central cluster, with the gateway as the relay
   address, accepting replies from the cluster's egress address.
6. Routes and filters over the site's WAN link so the provisioning subnet
   reaches only the central DHCP and boot service addresses, and no customer
   network, BMC network or other internet address, and so the central cluster
   reaches every relay address.
7. DHCP snooping and source address binding on the provisioning VLAN.
8. LLDP on server ports.
9. Switch and port names in Fleet's cable records that match the network
   owner's.
10. The base configuration above.
11. Firmware that boots over UEFI HTTP boot, with its DHCP timeout measured
    against the round trip over the WAN link during qualification.

## Boot network lab

`task boot-network:kea-lab` (`hack/boot-network/kea-lab.sh`) runs ISC's Kea
image, the real synchronizer, and the site's feed listener over TLS on one
container bridge, in the `colima` Docker context by default. Kea runs with the
component's capabilities and socket directory. A lab program
opens and closes boot admissions in a real site store, and a `udhcpc` client
with a chosen MAC asks for an address. It passes only if:

1. a boot NIC with no open admission gets no answer;
2. the reserved boot NIC gets exactly its boot address while its admission is
   open, and another NIC gets none; and
3. after the admission closes and Kea reports the withdrawal, the boot NIC gets
   no answer.

The lab proves the feed, the synchronizer and reservation-gated answers in a
real DHCP exchange. With no relay, its Kea answers the client directly on a raw
socket, where the central Kea answers relays on a UDP socket. It has no VLAN, no
switch and no firmware, so it proves none of the network operations
requirements.

The synced Redfish acceptance (`run.sh --redfish --synced-dhcp`) goes further.
Its boot addresses come from the real IPAM service (`milo-os/ipam` v0.6.0),
which runs with its own PostgreSQL and with quota off, and which the provider
project's Milo API aggregates. A lab pool hands out only 192.168.77.100–199.
The acceptance asserts that every address Kea leased was allocated by IPAM to
that operation's own claim during its boot, and that no claim or allocation
remains afterwards. It does not prove quota, Milo's production IAM, or pool
exhaustion through IPAM. See [IPAM in the lab](redfish-lab.md#ipam-in-the-lab).

## Implemented versus proposed

| Behavior | Status |
| --- | --- |
| Boot addresses claimed from IPAM per operation, checked at admission, and released only after the operation ended unheld | Implemented; tested against a real API server with a stand-in for IPAM's claim API. The synced Redfish lab claims from real IPAM, but no synced run has passed yet |
| Boot NIC from Device inventory through the admission snapshot; enrollment without MACs or addresses | Implemented; unit tested |
| Boot address source seam and admission checks by claim kind | Implemented; tested against a real API server |
| NSO boot attachment source, off by default | Implemented against NSO's real types and an assumed contract; tested with a fake client and with a test realizer on a real API server. NSO does not implement the contract yet |
| Reservation feed, authenticated applied reports, served and withdrawn gates over every reservation of the Device | Implemented; unit tested with a fake BMC and synchronizer |
| Reports bound to feeds the feed served, and refreshed reports of an unchanged feed | Implemented; unit tested, including a forged issue time, another instance's feed, a feed restart and an instance that never fetched the reservation |
| Expected DHCP instance set in the enrollment: the feed refuses other instances, withdrawal needs every expected instance's report of a feed issued after the admission, and retirement only by shrinking the set | Implemented; unit tested, including an instance that never reported and one that stopped after fetching the reservation. Restarting the workers and the feed after a change is an operator step |
| Refused contacts recorded and blocking withdrawal, so a removed instance whose synchronizer still polls keeps its operations unknown | Implemented; unit tested, including the rate limit, an unauthenticated request and a log that cannot be written. A removed replica whose synchronizer stopped while Kea serves is not detected |
| Kea synchronizer: containing-subnet placement, report only after Kea accepted and names the revision, re-apply after a restart or an outside reload | Implemented; unit tested against a fake Kea control socket |
| Reservations dropped at their expiry without the feed, limited to declared address ranges, and cleared by a restarted synchronizer that has no feed; a changed token file used without a restart | Implemented; unit tested against a fake Kea control socket. A lease already given is not ended |
| Feed over TLS beside the boot service; Kea and the synchronizer as a central component, several instances behind one UDP 67 load balancer | Implemented; render checked in CI, and reservation-gated answers proved by the boot network lab with real Kea. Not deployed, and relayed requests across a WAN are not exercised |
| Boot service and boot files in the central cluster, serving a UEFI HTTP boot loader | Proposed for installation. The [HTTPS boot diagnostic](https-boot-diagnostic.md) serves a non-installing loader over HTTPS from a separate service |
| Relay, provisioning VLAN, isolation and LACP fallback at a site | Network operations; see the [server networking enhancement][server-networking] |
| Telling firmware what to boot in synced mode (Redfish `HttpBootUri` for UEFI HTTP boot, or the DHCP boot-file option above) | Proposed for installation; the Redfish worker still arms `Pxe`. The [HTTPS boot diagnostic](https-boot-diagnostic.md) arms `UefiHttp` with `HttpBootUri` once, and the base configuration's HTTP boot class names a loader the boot service does not serve yet |
| DHCPv6 reservations | Proposed; the feed accepts IPv6, the Kea DHCPv4 synchronizer and the claim reject it |
| Lab acceptance in synced mode | Implemented as `run.sh --redfish --synced-dhcp`, with IPAM v0.6.0 (its own PostgreSQL, quota off) aggregated by the provider Milo API; not yet run. See [IPAM in the lab](redfish-lab.md#ipam-in-the-lab) |

[server-networking]: https://github.com/datum-cloud/fleet/pull/186
