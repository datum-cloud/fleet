# Test harnesses

[Implementation status](README.md) · [Operations guide](../operations/README.md)

Three harnesses exercise Fleet without production authority. Each is test
only, and no production overlay may consume its fixtures.

## Standalone smoke

`cmd/fleet-standalone-smoke` runs the phases of the
[standalone smoke](../operations/standalone-smoke.md) and the custody
coordinator they rely on, in one kind cluster. The fixture uses two namespaces
as project stand-ins and one synthetic machine with 24 cores and 128Gi of
memory. The phases are allocate (one claim binds, the competing claim stays
pending), install (one digest-pinned `DeviceInstallation` through the
simulator, idempotent across restarts), reinstall (a successor that names its
predecessor and keeps the allocation) and release (a `DeviceWipe` under a fence
above both installations, then the waiting claim binds).

The phases run as the Metal provider, with the coordinator's and the release
controller's tokens in their own clients. The capacity projector runs in the
smoke, so the harness writes only the fixture's public status. It does not
patch custody or operation status or strip finalizers. The script derives a
source-specific image tag and verifies the running workloads use it.

The smoke does not model Milo project APIs, caller identity, IAM, entitlement,
quota or purge. It requests no interface, so network and address output is
blank.

Standalone-only Kustomize roots mark every object with
`fleet.datumapis.com/standalone-only: "true"`. CI builds every Kustomization
under `config/` and rejects any non-standalone root that references the
standalone or simulator definition roots, directly, through generators or
through RBAC and Secret content. This is a packaging boundary, not an
authorization mechanism.

## Simulator site

`cmd/fleet-simulator` is a test-only site that exercises delivery and recovery
before real hardware. It serves the site HTTP API (`internal/site/siteapi`)
behind a bearer token: it takes an assignment (`PUT /v1/assignments`), reports
a Device's fences (`GET /v1/fences/{namespace}/{name}`), lists results
(`GET /v1/results`) and forgets one the coordinator answered
(`DELETE /v1/results`). It never contacts real hardware.

Its workers (`internal/site/simwork`) run on the
[site framework](device-custody.md#site-execution) and keep a
simulated server in fenced records, so an older fence is refused and a newer
assignment stops an older worker. With `--discover` it also writes fixture
discovery for its enrolled Devices. The site store is the process's memory, so
a restart forgets fences, servers and runs in progress. The runtime listener
defaults to loopback, request bodies and timeouts are bounded, and it refuses
to start without a token and an enrollment. The site API is an internal alpha
interface with no compatibility promise.

## Milo acceptance harness

`test/acceptance/milo` is a non-effectful boundary for the live Milo
acceptance. It requires exact Project lifetimes, Fleet and Milo revisions,
digest-pinned manager and simulator images and explicit credential paths. It
writes sanitized JSON and JUnit evidence through a three-file allowlist into a
fresh directory, rejects symlinks and shared credential files, and uses closed
vocabularies for reasons instead of raw errors.

The live command always stops after structural validation with `Blocked`,
because the protocol probes and live scenario executor do not exist. It loads
no kubeconfig and contacts no cluster. It demonstrates fail-closed behavior,
not Milo acceptance. See its [README](../../test/acceptance/milo/README.md) and
the [coverage inventory](../../test/acceptance/coverage.md).
