# Running-host commissioning in staging

Use `RunningHostSSH` only for an explicitly authorized, unoccupied, already-running Ubuntu staging Device. Drain other users first. The plan authorizes full CPU load, memory pressure and **one Redfish `GracefulShutdown` request**. Confirm the pinned System advertises this action and Ubuntu handles a graceful power request. Without support the worker refuses before launching the workload. An ambiguous response is not permission to retry: the worker only polls the authenticated System for `Off`. There is no hard power-off fallback.

The workload uses every online logical CPU (it refuses restricted affinity), verifies two deterministic patterns over approximately half of Linux `MemAvailable`, and leaves headroom for the running OS. Each CPU runs for at least the specified duration on a pass. This does not test every physical address, bootability, installation or disk erasure. The OS, Python interpreter and SSH daemon must be trusted and must not log secret-bearing stdin or dump worker memory.

## Deploy before submitting

Drain outstanding commissioning work. Install both provider CRD schemas (`DeviceCommissioningPlan` and `DeviceCommissioning`) and deploy the manager and the site from the same revision as the workload below.

The site that runs the workload is either of these, with the same enrollment, BMC credential files and SSH key:

- The [hardware site](hardware-site.md) beside the coordinator, in a development environment.
- A cell's site process in hardware mode, deployed from [`config/site/hardware`](../../config/site/hardware): `fleet-multiplane site` with `FLEET_SITE_PROVIDER=hardware`, `--config-file`, `--bmc-credential-dir` and `--ssh-key-file`. It receives the assignment as a handoff. Its ServiceAccount has the grants in [`config/site/identity/site.yaml`](../../config/site/identity/site.yaml): watch on its cell's handoffs, the handoff status write, and the leader Lease in its own namespace. See [hardware cell deployment](site-execution.md#hardware-cell-deployment).

Before submitting, verify `/usr/bin/python3` (Python 3.8+) and the DMI product UUID on the host, and that the site can reach the host and its BMC as [the hardware site describes](hardware-site.md#how-it-reaches-a-server), or through the Device's [BMC gateway](site-execution.md#enrollment). Do not add a NetworkBoot offer, boot image, serial port or DHCP server for this method.

On a cell that already runs the earlier commissioning dispatcher under kro, delete the dispatcher instance and its resource graph before you remove kro. If kro goes first, nothing is left to finish their deletion and they can stay terminating.

The site keeps its state in memory and needs no volume. Do not restart it while a commissioning runs: a restarted site that is handed the assignment again runs it from its first step.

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

Review the plan, including `supersedes`, inspection, duration (whole seconds, 1 minute–24 hours), and power-off authorization. Ensure only the intended Device has the target label. An inventory editor applies that label; plan author and commissioning operator each use their own authorized identity. Add creator UID/`--uid` if the credential carries one.

```sh
kubectl --context "$INVENTORY" -n "$NS" label device "$DEVICE" "fleet.datumapis.com/burnin-target=$DEVICE_UID"
kubectl --context "$AUTHOR_CONTEXT" create -f "$RUN/plan.json"
kubectl --context "$PROVIDER" -n "$NS" get devicecommissioningplan "$NEW" -o json > "$RUN/current.json"
go run ./hack/commissioning-request commission --plan "$RUN/current.json" --device "$RUN/device.json" \
  --username "$OPERATOR" --reason 'Authorized staging CPU/memory test and final Redfish Off; no PXE or wipe' \
  > "$RUN/request.json"
kubectl --context "$OPERATOR_CONTEXT" create -f "$RUN/request.json" -o name
```

Watch that exact operation and its existing `MachineCapacity`. A successful pass has `burnIn.method=RunningHostSSH`, the pinned workload digest, admitted duration or longer, `redfishOff=true`, and the `ssh-burnin` and `redfish-off` steps. A failed workload can produce a proven **Failed verdict** (operation Succeeded); it is not capacity readiness. A missing callback, an early pass, a lost worker or an unverified Off after effects ends the operation **Failed**. The server then leaves the pool: its capacity is not Prepared, with reason `CommissioningFailed`, until a newer commissioning passes. The workload may still be running on the host, so read the server's power state and check the host before you submit again. Do not edit status or infer Off from a lost SSH session. Independent discovery, custody, cleaning and allocation-policy gates still apply.

Offline validation: run `python3 -B internal/site/redfishwork/running_host_workload_test.py` and `go test -race ./internal/site/redfishwork -run TestRunningHostCommissioning`. With `KUBEBUILDER_ASSETS` set to the local envtest binaries, run `go test -race ./internal/allocation -run TestRunningHostTargetAndProjection`. These checks do not qualify a real host or authorize deployment.
