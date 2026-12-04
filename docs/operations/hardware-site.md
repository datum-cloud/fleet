# Hardware site over the site API

`fleet-hardware-site` is a site of real servers that the coordinator reaches
over the [site API](../../internal/site/siteapi/server.go), as it reaches the
simulator. It runs beside the coordinator in the non-production
`synthetic-staging` overlay. Use it to commission an unoccupied, already
running server in a development environment.

It is not the physical cell: the coordinator reaches it over HTTP and admits
its work on the explicit routing alone, without the hub and site handoff. The
manager accepts its routing flag only together with `--synthetic-staging`,
which production does not set. A physical cell runs the same enrollment and
workers in its own site process; see
[hardware cell deployment](site-execution.md#hardware-cell-deployment).

## What it does

The site serves one operation kind, `DeviceCommissioning`, with the
[running-host burn-in](running-host-commissioning.md): full CPU load and a
memory check on the running OS, then one Redfish `GracefulShutdown` and a
verified `Off`. It installs nothing, wipes nothing and offers no delivery
method.

The site keeps its working state for the life of its pod and needs no
volume. A pod that restarts forgets the fence it confirmed and any run in
progress: that operation ends `Failed` at its deadline, which frees the
Device, and the operator submits a new one. Do not roll the Deployment while a commissioning runs.

## How it reaches a server

| Path | Detail |
| --- | --- |
| Host | One SSH connection as `root`, accepting only the enrolled host key. The workload arrives on that connection. |
| Result | The host's sshd forwards a loopback port back over the same connection. The workload posts its verdict there over TLS, to a certificate made for that run, with a token it received on stdin. No address of the site is reachable from the host. |
| BMC | Redfish over a TCP relay: a second SSH host that can reach the BMC network. TLS runs end to end, and the client accepts only the approved BMC key, so the relay sees neither the credential nor the session. A Device may instead name a `bmc.gateway`, a TCP forwarder to its BMC, under the same pin; a site has a relay or gateways, never both. See [enrollment](site-execution.md#enrollment). With neither, the site connects directly. |

The relay must stay up for the whole run and must not be a server this site
commissions: the run ends by powering its server off and then reads the BMC
again. The site holds one SSH connection to the relay and one to the host
under test.

## Inputs the environment supplies

The overlay ships the Deployment, Service and network policy.
The objects below name real hardware or hold secrets, so the environment
creates them in `fleet-system`. Keep their contents out of Git.

| Object | Key | Content |
| --- | --- | --- |
| ConfigMap `fleet-hardware-site-enrollment` | `site.json` | The site's enrollment, below |
| ConfigMap `fleet-site-api-sites` | `routing.json` | The manager's routing, below |
| Secret `fleet-hardware-site-auth` | `token` | The site API bearer token, one line. The manager and the site both mount it. |
| Secret `fleet-hardware-site-bmc` | `<device>.username`, `<device>.password`, `<device>.tlsPublicKeySHA256` | Each Device's BMC credential and the key an operator approved, by Device name |
| Secret `fleet-hardware-site-ssh` | `id` | The site's SSH private key |

Enrollment, with synthetic values:

```json
{
  "site": "example",
  "relay": {"endpoint": "198.51.100.40:22", "hostKey": "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"},
  "devices": {
    "default/server-example-031": {
      "bmc": {"endpoint": "https://192.0.2.31:443", "systemID": "Self", "systemUUID": "00000000-0000-4000-8000-000000000031"},
      "ssh": {"endpoint": "198.51.100.31:22", "hostKey": "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}
    }
  }
}
```

The BMC endpoint and system UUID must equal the Device's recorded endpoint and
identity exactly: the site compares them with each admitted snapshot. A host
key is the fingerprint `ssh-keygen -lf` prints for the host's Ed25519 key, or
for its ECDSA or RSA key if it has no Ed25519 key. This holds for every
running-host worker, the physical cell's included: an enrollment that pinned
another key type on a host that also has an Ed25519 key is refused until it
pins the Ed25519 fingerprint. A Device name is enrolled once, whatever its
namespace, because credential files are named for it alone.

Routing, read by the manager's `--site-api-config`:

```json
{"sites": [{"name": "example", "url": "http://fleet-hardware-site.fleet-system.svc:8091",
  "tokenFile": "/var/run/fleet/hardware-site/token", "devices": ["server-example-031"]}]}
```

One site serves each Device. The manager refuses a Device that the synthetic
enrollment or another site already serves, and a Device left out of every
routing is served by no site. The manager reads routing at start; the site
reads its enrollment at start and its credentials on every use.

## Prepare the hosts

1. Authorize the site's public key for `root` on each enrolled server. The
   server needs `/usr/bin/python3` (3.8 or later) and an sshd that allows TCP
   forwarding.
2. On the relay, authorize the same key for forwarding only, to the BMC
   addresses it relays:

   ```text
   restrict,port-forwarding,permitopen="192.0.2.31:443" ssh-ed25519 AAAA... fleet-hardware-site
   ```

3. Approve each BMC's key as [BMC discovery](bmc-discovery.md) describes, and
   put that same digest in the BMC Secret.

The SSH key is `root` on every enrolled server. Use a key made for this site,
and remove it from the hosts when the site is retired.

## Commission a server

Follow [submit a distinct plan and request](running-host-commissioning.md#submit-a-distinct-plan-and-request).
The Device needs the target label and a current running-host plan. A Device
with no custody gets one with holder `None`, usable at once.
The deployment steps of that guide describe the physical cell and do not
apply here.

Offline checks: `go test -race ./cmd/fleet-hardware-site ./cmd/fleet-manager ./internal/site/... ./internal/redfish`
and `./hack/validate-synthetic-staging-render.sh`. They use synthetic SSH and
Redfish peers and do not qualify a server.
