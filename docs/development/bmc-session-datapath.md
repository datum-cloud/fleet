# BMC session data path

[Implementation status](README.md) · [Secure BMC access proposal](https://github.com/datum-cloud/fleet/pull/41)

A BMC management session lets a customer reach the BMC of an allocated Machine
through a short-lived Redfish endpoint. This page covers the data path: the
customer's connector, the relay, the site gateway, and the virtual Redfish
service the gateway serves.

```text
customer Redfish tool ── HTTPS, local credentials ──> connector (loopback)
                                                        │ outer TLS to the relay
                                                        │   inner TLS 1.3, gateway cert pinned
                                                        │     HTTP/1.1, every request signed
                                                        v
                                                      relay ── splices ──> site gateway ──> BMC
                                                                (site dials out)
```

**Status:** the packages and both binaries are implemented and tested in
process, end to end, against a fake BMC connection. The site worker that
starts a gateway for each `DeviceManagementSession` is implemented; see
[the site worker](device-custody.md#the-site-worker). The `fleet` image
carries the relay, and `config/components/bmc-session-relay` packages it. The
connector creates sessions through the
[`MachineManagementSession` API](bmc-management-sessions.md).

## Packages

| Package | What it does |
| --- | --- |
| `internal/bmcsession/proof` | Signs and verifies the per-request proof with the session's Ed25519 key. Keeps used nonces in memory. |
| `internal/bmcsession/redfishview` | The virtual Redfish service: one system, an allowlist of reads and commands, and profile gating. Acts through a `Connection` that `*site.RedfishConnection` satisfies, and runs each command through a `Step` hook. |
| `internal/bmcsession/relay` | The relay server, its client, and the `Listener` and `Dialer` interfaces that the gateway and connector use. |
| `internal/bmcsession/gateway` | The site side: the per-session certificate, a one-connection listener, the proof middleware, and `Serve`. |
| `internal/bmcsession/connector` | The customer side: creates the session through a `Sessions` interface, reaches the gateway, and serves Redfish on loopback. |
| `cmd/fleet-bmc-relay` | The relay binary. |
| `internal/bmcsession/sessionclient` | The connector's `Sessions`, through the `MachineManagementSession` API. |
| `internal/bmcsession/machineaction` | Runs one power or boot command through a session's local endpoint, and reports it from the session's recorded result. |
| `cmd/datumctl-metal` | The datumctl plugin `datumctl metal`: `bmc`, `power`, `boot` and `access`. |

## Wire protocol

### Relay

Sites and connectors reach the relay over TLS 1.3 with the ALPN protocol
`fleet-bmc-relay/1`. Each sends one line:

| Line | Sent by | Reply |
| --- | --- | --- |
| `REGISTER <site> <route> <token>` | A site gateway | `WAIT` once the relay holds the route, then `PAIRED` when a connector arrives |
| `CONNECT <route>` | A connector | `PAIRED` |

A refusal is `ERROR <code>`, and the relay then closes the connection. The codes
are `bad-preface`, `unauthorized`, `route-unavailable`, `route-exists`, `limit`
and `shutting-down`. After `PAIRED` the relay copies bytes both ways until either
side closes.

- A route ID is 16 to 128 characters of `A-Z`, `a-z`, `0-9`, `_` and `-`. The
  gateway makes a random one for each session.
- The first connector consumes a route. A second connector gets
  `route-unavailable`.
- A site name is a DNS label. Its token must match the token on record for that
  site, so one site's token cannot register for another.
- A site that disconnects while it waits releases its route.

### Gateway stream

Inside the relay stream, the connector and gateway run TLS 1.3 with the ALPN
protocol `fleet-bmc-redfish/1`. The gateway presents a self-signed Ed25519
certificate made for the session. The connector accepts only the certificate
whose SHA-256 DER digest equals the session's published pin, so the relay
cannot read or change the stream.

The stream carries HTTP/1.1. The gateway serves exactly one connection per
session, with no idle timeout. The connector sends requests over it one at a
time.

### Request proof

Every request carries three headers:

| Header | Value |
| --- | --- |
| `X-Fleet-Session-Timestamp` | Unix seconds |
| `X-Fleet-Session-Nonce` | 24 random bytes, base64url |
| `X-Fleet-Session-Signature` | Ed25519 signature, standard base64 |

The signature covers these lines, joined by newlines:

```text
fleet-bmc-session-proof/v1
<method>
<request target, exactly as sent: escaped path and query>
<lowercase hex SHA-256 of the body>
<route ID>
<audience>
<timestamp>
<nonce>
```

The gateway checks the signature against the session's public key and against
its own route and audience, not against values the request sends. The audience
is the gateway certificate's pin unless the site sets another. A timestamp more
than 30 seconds from the gateway's clock is refused. A nonce is accepted once.
The gateway checks the nonce only after the signature verifies, so unsigned
requests cannot fill its nonce store.

A session public key is written as `ed25519:` and the key in standard base64.

## Redfish profile

The gateway serves one system, `/redfish/v1/Systems/1` by default. Its service
UUID is derived from the session, and no ID names the Device.

| Request | Profiles |
| --- | --- |
| `GET` the service root, `SessionService` and its `Sessions` collection | All |
| `GET /Systems` and the system | All |
| `GET /TaskService`, its `Tasks` collection and each task | All |
| `POST .../Actions/ComputerSystem.Reset` with `On`, `ForceOff`, `ForceRestart` or `PowerCycle` | Power, Boot |
| `PATCH` the system with only `Boot.BootSourceOverrideEnabled: Once` and `BootSourceOverrideTarget` set to `Pxe` or `Hdd` | Boot |

- A reset type or boot target must also be one the BMC advertises.
  `redfishview.CapabilitiesOf` reads them from the verified `redfish.System`.
- Everything else is refused. This includes other paths and methods, a query
  string, percent-encoding, dot or empty segments, and a body with a duplicate
  key, an extra field, or more than 16 KiB.
- The connector handles login itself. It answers `POST` to `Sessions` with a
  local token. The gateway never creates a session on the BMC.

Commands run one at a time. A session may send at most 64, and each runs for up
to two minutes, even if the client disconnects. Before a command, the handler
reads the system and passes that state in the step payload. If the command
fails after it may have reached the BMC, the handler never sends it again. It
reads the system and returns `502` with `Fleet.1.0.CommandOutcomeUnknown` and
the state it read. The command's task records the same message.

## What the site worker wires

The site worker, `internal/site/sessionwork`, runs the session as a Device
operation kind. It owns the journal, the fence and the deadline. The data path
packages hold none of them. In outline:

```go
conn := work.Connection.(*site.RedfishConnection)
view := &redfishview.Handler{
    Connection:   conn,
    Profile:      redfishview.ProfileBoot,
    Capabilities: redfishview.CapabilitiesOf(conn.System),
    SessionID:    sessionName,
    Step: func(ctx context.Context, name string, payload any, send func(context.Context) error) error {
        // Check the pinned key and the system's identity again here, then:
        return work.Step(ctx, site.Step{Name: name, Payload: payload, Send: send})
    },
}
cert, _ := gateway.NewCertificate(lifetime)
route := gateway.NewRouteID()
err := gateway.Serve(ctx, relayClient, route, view, gateway.Config{
    Certificate: cert,
    ClientKey:   clientKey,
    Ready:       func() { /* publish route, cert.Pin and relay URL */ },
})
```

Ending `ctx` closes the stream at once. `Serve` then waits for a command that is
still running before it returns. The worker builds the session's evidence from
its journal rather than `view.Commands()`, so a stop settles the same record.
`Ready` publishes the route and pin as the operation's progress; see
[Publishing the connection](device-custody.md#publishing-the-connection).

## Relay deployment contract

The [relay runbook](../operations/bmc-session-relay.md) covers deploying it
and configuring sites.

- **Replicas:** one. Routes live in memory, and a site and its connector must
  reach the same replica.
- **Listener:** TLS on `--listen` (default `:7443`). The certificate and key come
  from `--tls-cert` and `--tls-key`, such as a mounted cert-manager Secret. The
  relay reloads them when either file changes.
- **Site tokens:** `--site-tokens` is a directory with one file per site, named
  for the site and holding its token, such as a mounted Secret whose keys are
  site names. Each registration reads the file again, so a rotated token
  applies without a restart. A site with no file cannot register.
- **Site side:** each site needs its token, the relay's address and roots that
  trust its certificate. Sites connect outbound only.
- **Connector side:** a session's relay URL is `tls://host:port` or
  `https://host[:port]`. Both mean TLS to that address.
- **Bounds:** `--max-routes`, `--max-routes-per-site`, `--max-connections` and
  `--preface-timeout`.
- **Shutdown:** on `SIGTERM` the relay stops accepting connections and releases
  every route that waits, so its sites register again. Streams already paired
  keep running for `--shutdown-timeout` (default 30 seconds), then close.
- **Holds no secrets of the session:** the relay sees only encrypted inner TLS,
  route IDs and site tokens. It holds no BMC credential and no session key.

## Decisions

- **Fleet's own relay for now.** The gateway uses `relay.Listener` and the
  connector uses `relay.Dialer`. Compute's relay can replace this one by
  implementing both. The gateway still terminates the inner TLS and checks
  each proof, so the change does not touch the security model.
- **The connector ships in a datumctl plugin binary.** It reads the project
  and credentials through datumctl's plugin SDK, or a kubeconfig named with
  `--kubeconfig` and `--context`. See
  [the datumctl metal plugin](bmc-management-sessions.md#the-datumctl-metal-plugin).
- **No journal in the data path.** Commands go through the `Step` hook, which
  the site worker wires to `Work.Step`. Nonces, tasks and the session key live
  only in memory.

## Commands

```sh
go test -race ./internal/bmcsession/... ./internal/site/sessionwork ./cmd/fleet-bmc-relay ./cmd/datumctl-metal
go build -o bin/fleet-bmc-relay ./cmd/fleet-bmc-relay
go build -o bin/datumctl-metal ./cmd/datumctl-metal
```

Run a local relay with a synthetic certificate and one synthetic site token:

```sh
dir=$(mktemp -d)
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 \
  -subj /CN=relay.example.invalid -addext subjectAltName=DNS:relay.example.invalid \
  -keyout "$dir/tls.key" -out "$dir/tls.crt"
mkdir "$dir/site-tokens"
openssl rand -hex 32 >"$dir/site-tokens/site-a"
go run ./cmd/fleet-bmc-relay --listen 127.0.0.1:7443 \
  --tls-cert "$dir/tls.crt" --tls-key "$dir/tls.key" --site-tokens "$dir/site-tokens"
```

`internal/bmcsession/connector/e2e_test.go` runs the whole path in one process:
the connector, the relay over TLS, and the gateway serving the Redfish view
against a fake BMC connection.
