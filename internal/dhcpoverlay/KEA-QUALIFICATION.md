# Isolated Kea control qualification

Observed 2026-12-02 UTC (2026-12-01 America/Chicago). This is a local,
synthetic configuration experiment, not SRV3 packet or installation evidence.

## Tested boundary

The composer at source SHA-256
`ba17cb1cd570bcfd2d6f7ef93615d260b5186c15de6b5c36bbc88e3b7aa86afd`
generated a configuration consumed by the pinned Linux amd64 image:

```text
docker.cloudsmith.io/isc/docker/kea-dhcp4:3.0.3@sha256:ab73f52bca146a8df749490d464ca3b3f21cd00e114e6ed01cbb85b1bfc5ca32
```

The container used `--network none`, no published ports, an empty DHCP interface
list, a read-only root, writable temporary runtime state, and direct HTTP control
on its own `127.0.0.1:8000`. All capabilities were dropped except
`NET_BIND_SERVICE` and `NET_RAW`; no-new-privileges was set. It ran in the existing
local Docker environment, not the staging cluster. No image was built.
The owned container and its anonymous volumes were removed after the test.

The synthetic base used subnet `192.0.2.16/28`, two relay addresses, a router
option, short lease settings, and six reservations: three pairs of distinct MACs
sharing one address per pair. These were synthetic identities, not live assets.
Only `02:00:00:00:03:01` at `192.0.2.23` received `next-server` and
`boot-file-name`; its sibling reservation and the other two pairs stayed intact.
The boot URL used `example.invalid` and was never fetched.

## Results

1. Kea started and answered `status-get` with result zero.
2. `Compose` accepted the exact synthetic authorization and produced the overlay.
3. Direct HTTP `config-set` accepted the generated configuration.
4. `config-get` returned an effective `Dhcp4` object equal to the baseline
   effective object except for the two selected reservation fields. Comparison
   covered the whole object, not just reservation count or those fields.
5. The returned effective hash matched the hash acknowledged by `config-set`.
6. Composing an empty overlay against the original base and applying it restored
   the complete effective baseline, including its hash. Baseline and withdrawal
   readback response bytes were identical.
7. After the adversarial review found unfiltered pool-level options, the fixed
   composer rejected selected-subnet pools containing options 66 and 67, despite
   an exact synthetic authorization and refreshed base digest. Kea `config-test`
   accepted each of those same configurations. This confirms that the refusal
   covers configurations Kea accepts; it does not measure packet precedence.
   The pool configurations were tested, not applied. The complete apply/withdraw
   experiment was rerun successfully against the fixed composer.

Readback includes defaults and inherited fields, and its response contains a
separate `hash`. Therefore a raw composer-output digest must not be compared
directly to a full `config-get` response digest. The initial exploratory
comparison correctly detected the changed response hash; the final assertion
compared the complete `Dhcp4` object and separately checked the apply/readback
hash match. No fields inside `Dhcp4` were excluded.

## Retained local evidence

The scratch bundle was retained outside the repository at
`/private/tmp/fleet-kea-overlay-qualification.VO2F6f`. It is not a durable CI
artifact and its presence must not be assumed on another machine.

| File | SHA-256 |
| --- | --- |
| `base.json` | `19100d1ea37e68bfe980f50b21a78ce9a42ee5f492412f74202b096836f3e9e1` |
| `composed.json` | `241d80a76158ef80d35f578712cc5507748c221bf3dc693f8154c10dc0d2c194` |
| `baseline-readback.json` | `931ee525847e024395d5991406b0b9603f8db142dfffb3bcd6d5d8dfbea8af01` |
| `overlay-readback.json` | `a7b5f0ac1df615c636259a6592da36078364c4cb8ce38009393a6af161008122` |
| `withdraw-readback.json` | `931ee525847e024395d5991406b0b9603f8db142dfffb3bcd6d5d8dfbea8af01` |
| `qualification.go` | `43ad3ff12723a4053ac56ab80a69bc0858e2d29aace0fdcafd175cdab10d2dd3` |
| `pool-option-66-validation.json` | `9a69d251f3fb97a8d083e4c334f30b6e01bfcff6412c30eec7ff060905747384` |
| `pool-option-67-validation.json` | `9a69d251f3fb97a8d083e4c334f30b6e01bfcff6412c30eec7ff060905747384` |

## Limits and next gates

The probe used BusyBox HTTP requests, not a deployed Fleet synchronizer. It
qualified one synthetic configuration's control API behavior, not UDP DHCP
packets, firmware boot, twelve live reservations, two-replica convergence,
lost acknowledgments, restart recovery, authority provenance, or expiry.
No live DHCP configuration, network equipment, server power or disks changed.

An actuator still needs a pinned baseline/effective-readback contract, durable
feed replay protection, startup restoration, independently enforced expiry,
and fresh application/withdrawal evidence from every required replica.
A stopped synchronizer cannot withdraw fields from a still-running Kea process.
The pure composer does not supply that guarantee; this experiment does not
authorize rollout or weaken the protected Fleet installation refusal.
