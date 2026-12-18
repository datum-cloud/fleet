# BMC session relay

[Operations guide](README.md) · [BMC session data path](../development/bmc-session-datapath.md) ·
[Device management sessions](../development/device-custody.md#device-management-sessions)

A customer's BMC management session reaches the server through two hops: the
customer's connector dials the relay, and the site's gateway dials the relay
too. The relay splices the two. This page covers deploying the relay and
configuring a site to serve sessions through it.

**Status:** implemented and verified end to end in the
[standalone smoke](standalone-smoke.md#management-session), which deploys this
relay with a simulator site. No physical site has served a session yet.

## Deploy the relay

`config/components/bmc-session-relay` is the relay: one Deployment of the
`fleet` image running `/fleet-bmc-relay`, its Service on TCP 7443, and a
NetworkPolicy that admits that port and allows no egress.

The environment supplies:

| Object | Keys | What it holds |
| --- | --- | --- |
| Secret `fleet-bmc-session-relay-tls` | `tls.crt`, `tls.key` | The relay's serving certificate, such as one cert-manager issues. The relay reloads it when it changes. |
| Secret `fleet-bmc-session-relay-site-tokens` | One key per site, named for the site | The site's token. Each registration reads it again, so a rotated token needs no restart. A site with no key cannot register. |

The environment also exposes the Service where sites and connectors reach
it, such as through a TCP load balancer that passes TLS through. The relay
must stay one replica: routes live in its memory.

## Configure a site

A Redfish, hardware or simulator site serves sessions once these flags are
set. A site without them refuses every session as `UnsupportedKind`, before it
reads a credential.

| Flag | Value |
| --- | --- |
| `--bmc-session-relay` | The relay's `host:port`, which the site dials out to. Its host is the TLS server name. |
| `--bmc-session-relay-ca` | A PEM file of roots that trust the relay's certificate. Unset uses the system roots. |
| `--bmc-session-relay-token-file` | A file holding the site's token. It is read on each registration. |
| `--bmc-session-relay-endpoint` | The relay's public `https` URL, with no path. The site reports it, and the customer's connector dials it. |

The relay knows a cell site by its `--cell` name and the simulator by its
`--site` name, so the relay's token Secret has a key of that name.

For a physical cell, add `config/site/bmc-session-relay/component` to the site
root beside `config/site/hardware`. It adds the four flags and mounts:

| Object | Keys |
| --- | --- |
| Secret `fleet-site-bmc-session-relay` | `token`, the same value the relay holds under the cell's name |
| ConfigMap `fleet-site-bmc-session-relay-ca` | `ca.pem`, the roots that trust the relay's certificate |

The component names the synthetic `relay.example.invalid`. The environment
replaces both relay values with its own. The site's Pod stays
`ContainerCreating` until both objects exist.

## Enable sessions end to end

A customer's session becomes `Ready` only when all of these hold:

1. The relay runs, with its TLS Secret and a token for each site that serves
   sessions.
2. Each such site runs with the four relay flags above, and can reach the
   relay's address.
3. fleet-manager runs with `--management-sessions`, beside
   `--physical-customer-lifecycle` or `--synthetic-staging`. It reads each
   session's route and gateway pin from the `DeviceManagementSession` and the
   relay URL from the report of the site that runs the session.
4. The deploying repository binds `fleet.datumapis.com-device-session-requester`
   to the Fleet provider for Metal in the provider project, so it can create,
   read and stop `DeviceManagementSession` objects.
5. The offering allows the profile in `access.managementSessionProfiles`.
   `Power` and `Boot` also need `powerControl`.

The relay's public endpoint must be reachable from where customers run the
connector, and its certificate must chain to roots the connector trusts.
Connectors use the system roots unless the customer passes
`--relay-ca-file`.

A synthetic example, with the relay at `relay.example.com`:

```sh
fleet-multiplane site --cell ex1 \
  --bmc-session-relay=relay.example.com:7443 \
  --bmc-session-relay-endpoint=https://relay.example.com:7443 \
  --bmc-session-relay-token-file=/var/run/fleet/bmc-session-relay/token \
  --bmc-session-relay-ca=/etc/fleet-bmc-session-relay/ca.pem ...
fleet-manager --physical-catalog-publication --physical-customer-lifecycle \
  --management-sessions ...
```

The relay's token Secret then has the key `ex1`, holding the same token as
the site's file.

## What a site needs to reach

The site dials the relay's address over TLS 1.3. It never accepts an inbound
connection for a session. The relay holds no BMC credential and no session
key: it sees the site's token, route IDs, and the inner TLS between the
customer's connector and the site's gateway, which it cannot read.

## Check it

```sh
kustomize build config/components/bmc-session-relay
kustomize build config/site/bmc-session-relay/example
go test -race ./internal/site/sessionwork ./internal/bmcsession/...
task standalone:test
```

A session the site serves reports its route and gateway pin in the
`DeviceManagementSession`'s `status.evidence.connection` while it runs. A
site whose relay rejects its token never publishes one, and the session ends
`Failed` at its deadline.
