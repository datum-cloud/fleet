# Running-host commissioning in staging

Use `RunningHostSSH` only for an explicitly authorized, unoccupied, already-running Ubuntu staging Device. Drain other users first. The plan authorizes full CPU load, memory pressure and **one journaled Redfish `GracefulShutdown` request**. Confirm the pinned System advertises this action and Ubuntu handles a graceful power request. Without support the worker refuses before launching the workload. An ambiguous response is not permission to retry: the worker only polls the authenticated System for `Off`. There is no hard power-off fallback.

The workload uses every online logical CPU (it refuses restricted affinity), verifies two deterministic patterns over approximately half of Linux `MemAvailable`, and leaves headroom for the running OS. Each CPU runs for at least the specified duration on a pass. This does not test every physical address, bootability, installation or disk erasure. The OS, Python interpreter and SSH daemon must be trusted and must not log secret-bearing stdin or dump worker memory.

## Deploy before submitting

These steps deploy the physical cell's member. A development environment can
instead run the [hardware site](hardware-site.md) beside the coordinator; then
skip to the plan and request.

1. Drain outstanding commissioning work. Install both updated provider CRD schemas (`DeviceCommissioningPlan` and `DeviceCommissioning`), and deploy the matching manager and physical member built from the same revision as the workload below. Use the [commissioning member build](../../build/commissioning-member.Dockerfile), not the unrestricted lab binary. Keep the owner-approved Device UID, BMC pin, TLS target and [journal](commissioning-journal.md) intact; do not initialize or reset an existing fence. Retain the existing observer and [owner-authorized per-handoff launch procedure](member-dispatch.md); the repository does not supply a site launcher or callback ingress. Configure the trusted launcher's worker template for this exact Device; never mount its SSH key on a recovery worker.
2. Select `FLEET_BURNIN_METHOD=RunningHostSSH` on this Device's worker and observer. Use `FLEET_REDFISH_ENROLLMENT='{"dhcp":"static","targets":[]}'` (target still comes from the owner ledger); for a dedicated observer with no installation offer, point `-delivery-methods` at a file containing `[]`. Do not add a NetworkBoot offer, receipt reader, boot image, serial port or DHCP server. Leave current independent installation offers alone if applicable.
3. Confirm the [owner's SSH enrollment](member-enrollment.md#running-host-ssh). Stop if this member's existing retained decision lacks SSH: changing its ledger entry is not a migration. Never mount the root key, on any Pod. Verify `/usr/bin/python3` (Python 3.8+), DMI product UUID and direct TCP reachability. Set only the callback configuration on the selected worker:

   ```sh
   FLEET_CALLBACK_LISTEN=0.0.0.0:8443
   FLEET_CALLBACK_ORIGIN=https://commission.example.test:8443
   FLEET_CALLBACK_CERT_FILE=/run/fleet-tls/tls.crt
   FLEET_CALLBACK_KEY_FILE=/run/fleet-tls/tls.key
   FLEET_CALLBACK_CA_FILE=/run/fleet-tls/ca.crt
   ```

   Publish these as worker environment variables. Route the origin to **only this worker** (end-to-end TLS, certificate valid for the origin, guest trusts the supplied CA). Restrict ingress to the approved host. Never enable header/body logging. A random in-memory token and assignment-specific callback URL are delivered through SSH stdin; they are not operator inputs or evidence.

For a site-bound worker, complete the [single-host authority cutover](credential-authority.md) before submitting. The observer needs named GET on the immutable authority ConfigMap and the existing owner-enrolled journal. Do not create a provider approval: the request helper pins the stored plan UID and digest, and the observer supplies the host binding independently.

## Submit a distinct plan and request

Use explicit staging credentials/contexts. From the repository root, with a private temporary directory, `OLD` the current plan for this Device and `NEW` an unused plan name, generate a candidate retaining the existing hardware requirements:

```sh
umask 077; RUN=$(mktemp -d)
kubectl --context "$PROVIDER" -n "$NS" get device "$DEVICE" -o json > "$RUN/device.json"
test "$(jq -r .metadata.uid "$RUN/device.json")" = "$DEVICE_UID" || exit 1
kubectl --context "$PROVIDER" -n "$NS" get devicecommissioningplan "$OLD" -o json > "$RUN/old.json"
DIGEST=sha256:$(shasum -a 256 internal/site/redfishwork/running_host.py | cut -d' ' -f1)
jq --arg name "$NEW" --arg old "$OLD" --arg uid "$DEVICE_UID" --arg digest "$DIGEST" \
   --arg author "$PLAN_AUTHOR" --arg duration "$APPROVED_DURATION" \
   '{apiVersion,kind,metadata:{name:$name,namespace:.metadata.namespace},spec} |
    .spec.creator={username:$author} | .spec.supersedes=[$old] |
    .spec.deviceSelector={matchLabels:{"fleet.datumapis.com/burnin-target":$uid}} |
    .spec.content.burnIn={method:"RunningHostSSH",image:{name:"running-host-cpu-memory",digest:$digest},duration:$duration}' \
   "$RUN/old.json" > "$RUN/plan.json"
```

Review the plan, including `supersedes`, inspection, evidence lifetime, duration (whole seconds, 1 minute–24 hours), and power-off authorization. Ensure only the intended Device has the target label. An inventory editor applies that label; plan author and commissioning operator each use their own authorized identity. Add creator UID/`--uid` if the credential carries one.

```sh
kubectl --context "$INVENTORY" -n "$NS" label device "$DEVICE" "fleet.datumapis.com/burnin-target=$DEVICE_UID"
kubectl --context "$AUTHOR_CONTEXT" create -f "$RUN/plan.json"
kubectl --context "$PROVIDER" -n "$NS" get devicecommissioningplan "$NEW" -o json > "$RUN/current.json"
go run ./hack/commissioning-request commission --plan "$RUN/current.json" --device "$RUN/device.json" \
  --username "$OPERATOR" --reason 'Authorized staging CPU/memory test and final Redfish Off; no PXE or wipe' \
  > "$RUN/request.json"
kubectl --context "$OPERATOR_CONTEXT" create -f "$RUN/request.json" -o name
```

Watch that exact operation and its existing `MachineCapacity`. A successful pass has `burnIn.method=RunningHostSSH`, the pinned workload digest, admitted duration or longer, `redfishOff=true`, and the `ssh-burnin` and `redfish-off` steps. A failed workload can produce a proven **Failed verdict** (operation Succeeded); it is not capacity readiness. Missing callback, early pass, worker loss or unverified Off after effects is **OutcomeUnknown**. Never resubmit it, edit status, delete the journal or infer Off from a lost SSH session. Use the documented recovery process; the guest may still be running. Independent discovery, custody, cleaning and allocation-policy gates still apply.

Offline validation: run `python3 -B internal/site/redfishwork/running_host_workload_test.py` and `go test -race ./internal/site/redfishwork -run TestRunningHostCommissioning`. With `KUBEBUILDER_ASSETS` set to the local envtest binaries, run `go test -race ./internal/allocation -run TestRunningHostTargetAndProjection`. These checks do not qualify a real host or authorize deployment.
