#!/usr/bin/env bash
# Individual acceptance steps. Each runs inside a bounded harness phase, prints
# only non-secret marker lines on stdout, and exits nonzero on any violation.
# Site execution is observed and disturbed only through the cell Kubernetes API.
set -euo pipefail
umask 077
step=${1:?step required}
state=${2:?private state directory required}
prefix=$(cat "$state/prefix")
[[ $prefix =~ ^fleet-mp-[a-f0-9]{8}$ ]] || { echo "unexpected prefix" >&2; exit 1; }
export DOCKER_CONTEXT=${FLEET_MULTIPLANE_DOCKER_CONTEXT:-colima-fleet-acceptance-tcg}
harness=(python3 hack/multiplane/harness.py)
host="$state/fleet-multiplane-host"
ns=fleet-coordination
helpers=hack/multiplane/k8s_evidence.py
# Lab-only deadline for the one short-deadline admission. The scenario needs
# time to journal the installer boot and delete the Machine before it
# expires, which takes seconds; production keeps its own deadline.
deadline=${FLEET_MULTIPLANE_INSTALLATION_DEADLINE:-2m}
[[ $deadline =~ ^[1-9][0-9]*[sm]$ ]] || { echo "FLEET_MULTIPLANE_INSTALLATION_DEADLINE must be seconds or minutes, such as 2m" >&2; exit 64; }

k() { kubectl --kubeconfig "$1" --request-timeout=20s "${@:2}"; }
cell() { k "$state/cell-admin.yaml" "$@"; }
platform() { k "$state/platform-admin.yaml" "$@"; }
flux() { python3 hack/multiplane/flux.py "$@"; }
# Explicit, recorded ownership transfer for fault injection: suspend the Flux
# object first so the harness is never a second concurrent writer.
suspend() { platform -n flux-system patch "kustomization/$1" --field-manager=fleet-fault-injection --type=merge -p "{\"spec\":{\"suspend\":$2}}" >/dev/null; }
site() { cell -n fleet-site "$@"; }
# The site is one Pod: the site process and the hypervisor are containers of it.
runtime() { site exec deploy/fleet-site -c libvirt -- "$@"; }
sitectl() { site exec deploy/fleet-site -c site -- fleet-multiplane "$@"; }
# The site process reads its dispatch switch from the mounted delivery
# ConfigMap every pass; the kubelet refreshes the file within a few minutes.
dispatching() {
 for _ in $(seq 1 90); do
  [[ $(site exec deploy/fleet-site -c site -- cat /etc/fleet-site-delivery/dispatch 2>/dev/null) != "$1" ]] || return 0
  sleep 2
 done
 return 1
}
py() { python3 "$helpers" "$@"; }
wait_api() {
 for _ in $(seq 1 120); do
  if k "$1" get --raw /readyz >/dev/null 2>&1; then return; fi
  sleep 1
 done
 echo "API did not recover: $(basename "$1")" >&2; return 1
}
assignments=coordination.fleet.datumapis.com/role=assignment
# Delivered assignments other than the commission phase's commissioning,
# which stays delivered for the rest of the run: one "name phase" line each,
# with the result phase the site process published, if any.
operation_handoffs() {
 cell -n "$ns" get machineallocationhandoffs -l "$assignments" -o json | python3 -c '
import json,sys
for h in json.load(sys.stdin)["items"]:
    if json.loads(h["spec"]["assignmentJSON"])["operation"]["kind"] != "DeviceCommissioning":
        print(h["metadata"]["name"], ((h.get("status") or {}).get("observation") or {}).get("result", {}).get("phase", ""))'
}
# The site results the site process publishes: only it writes handoff status.
local_phase() { operation_handoffs | awk '{print $2}' | tr -s '\n' ' ' | sed 's/^ *//;s/ *$//'; }
# The next Flux source revision number.
next_revision() { python3 -c 'import json,sys; print(max(r["revision"] for r in json.load(open(sys.argv[1]))) + 1)' "$state/flux-revisions.json"; }
# Provider-project custody digest: the spec, phase and fence of every custody
# record, operation and allocation; the records never leave memory.
custody_digest() { "${harness[@]}" custody-digest --state "$state"; }
# The Device's state in the site process's store: its fences and journal.
# The store lives in the site process's memory, so the site process answers.
device=$(python3 -c 'import sys; sys.path.insert(0, "hack/multiplane"); import harness; print(harness.DEVICE)')
journal_digest() {
 sitectl store --device "$device" | python3 -c '
import hashlib,json,sys
d=json.load(sys.stdin)
print(hashlib.sha256(json.dumps({k: d[k] for k in ("fence", "stopped", "journal")}, sort_keys=True).encode()).hexdigest())'
}
# The step the install has journaled once its installer boot was requested.
installer_step=installer-start
[[ $(cat "$state/site-provider" 2>/dev/null) != redfish ]] || installer_step=installer-power-on
scenario() { python3 hack/multiplane/scenarios.py "$@"; }
redfish() { [[ $(cat "$state/site-provider" 2>/dev/null) == redfish ]]; }
# Effects on servers, independent of the site journal: the hypervisor's
# running domains and its append-only QEMU logs, in both modes, and the lab
# BMC audit in Redfish mode. Mark them, then require none after the mark.
server_effects() {
 runtime sh -c 'virsh --connect "qemu:///system?socket=/run/fleet-libvirt/libvirt-sock" list --name && { ls -ln /var/log/libvirt/qemu 2>/dev/null || true; }' | python3 -c '
import hashlib,sys
print(hashlib.sha256(sys.stdin.buffer.read()).hexdigest())'
}
audit_mark() {
 server_effects > "$state/server-effects-mark"
 ! redfish || python3 hack/multiplane/redfish_steps.py audit-mark "$state"
}
audit_unchanged() {
 [[ $(server_effects) == "$(cat "$state/server-effects-mark")" ]] || { echo 'a domain started or a QEMU log changed' >&2; return 1; }
 ! redfish || python3 hack/multiplane/redfish_steps.py audit-unchanged "$state"
}
case "$step" in
 verify-contention)
  # Independently read public status: one Bound winner, one Pending loser.
  a=$(k "$state/consumer-a/management-project.json" -n default get machine allocation -o jsonpath='{.status.phase}/{.status.conditions[?(@.type=="Bound")].reason}')
  b=$(k "$state/consumer-b/management-project.json" -n default get machine allocation -o jsonpath='{.status.phase}/{.status.conditions[?(@.type=="Bound")].reason}')
  [[ $a == Bound/* && $b == Pending/InsufficientCapacity ]] || { echo "unexpected contention status: A=$a B=$b" >&2; exit 1; }
  printf 'contention: consumer-a %s; consumer-b %s\n' "$a" "$b"
  scenario contention "$state"
  ;;
 tenant-isolation)
  # Consumer A holds the Device and consumer B holds nothing. Nothing B's
  # side asks for reaches the site or the server.
  before=$(journal_digest)
  audit_mark
  "$host" tenant-isolation --config "$state/acceptance.json"
  [[ $before == "$(journal_digest)" ]] || { echo 'site store changed for an unheld tenant' >&2; exit 1; }
  [[ -z $(operation_handoffs) ]] || { echo 'an assignment was delivered for an unheld tenant' >&2; exit 1; }
  audit_unchanged
  ;;
 import-inert)
  scenario import-inert "$state"
  ;;
 staff-access)
  scenario staff-access "$state"
  ;;
 deadline-admit)
  # Consumer B's installation is admitted under a short deadline
  # (FLEET_MULTIPLANE_INSTALLATION_DEADLINE, two minutes by default) with
  # the lab boot hook armed: the site stays Ready and withholds every boot,
  # so the installer never runs and the worker waits for its receipt until
  # the deadline. Only this admission
  # uses the short deadline. A failure here restores the default
  # coordinator and clears the hook, so a rerun starts clean.
  trap 'bash hack/multiplane/coordinator.sh restart "$state" >/dev/null; sitectl boot-withhold clear' ERR
  sitectl boot-withhold arm
  bash hack/multiplane/coordinator.sh restart "$state" "--installation-deadline=$deadline" >/dev/null
  "$host" admit-install-b --config "$state/acceptance.json" >/dev/null
  bash hack/multiplane/coordinator.sh restart "$state" >/dev/null
  trap 'sitectl boot-withhold clear' ERR
  scenario wait-installer "$state" "$installer_step"
  trap - ERR
  printf 'deadline-admit: the second installation was admitted under a %s deadline and journaled its installer boot with the lab boot hook withholding it\n' "$deadline"
  ;;
 machine-delete)
  # The customer deletes Machine B mid-install. One release pass begins the
  # release, which must wait for the installation.
  k "$state/consumer-b/customer-project.json" -n default delete machine allocation --wait=false >/dev/null
  "$host" release-b --config "$state/acceptance.json" --once >/dev/null 2>&1 || true
  scenario release-waits "$state"
  ;;
 deadline-hold)
  trap 'sitectl boot-withhold clear' ERR
  scenario deadline-hold "$state"
  # A staff recovery naming the wrong hold is refused before anything is
  # delivered or sent.
  before=$(journal_digest)
  audit_mark
  "$host" recovery-mismatch --config "$state/acceptance.json"
  [[ $before == "$(journal_digest)" ]] || { echo 'site store changed for a refused recovery' >&2; exit 1; }
  audit_unchanged
  # The hook withheld the installation's boot: it counted at least one
  # denial since it was armed.
  denied=$(sitectl boot-withhold denied)
  [[ $denied =~ ^[0-9]+$ ]] && (( denied > 0 )) || { echo "the lab boot hook denied no boot request: ${denied:-none}" >&2; exit 1; }
  # The release's wipe boots normally.
  trap - ERR
  sitectl boot-withhold clear
  printf 'deadline-hold: the lab boot hook denied %s boot requests\n' "$denied"
  ;;
 deadline-settled)
  scenario deadline-settled "$state"
  ;;
 commission-dispatch)
  # The commission phase needs the site to run work before any allocation
  # exists, so one source revision enables dispatch for it and the next
  # disables it again: the install below is still delivered before anything
  # runs it. The site process reads the switch every pass and is not
  # restarted.
  flux publish "$state" --revision "$(next_revision)" --site dispatch --purpose 'enable dispatch for commissioning' --cluster cell --cluster hub --cluster platform --timeout 600 >/dev/null
  dispatching true || { echo 'commissioning dispatch revision not applied' >&2; exit 1; }
  printf 'commission-dispatch: cell Flux enabled dispatch for the commissioning before any allocation\n'
  ;;
 commission-settle)
  # Disable dispatch again. The commissioning's delivered handoff stays,
  # answered, for the rest of the run.
  flux publish "$state" --revision "$(next_revision)" --site off --purpose 'disable dispatch after commissioning' --cluster cell --cluster hub --cluster platform --timeout 600 >/dev/null
  dispatching false || { echo 'dispatch-off revision not applied' >&2; exit 1; }
  [[ -z $(operation_handoffs) ]] || { echo 'an assignment other than the commissioning was delivered before any allocation' >&2; exit 1; }
  cell -n "$ns" get machineallocationhandoffs -l "$assignments" -o json | python3 -c '
import json,sys
kinds=[json.loads(h["spec"]["assignmentJSON"])["operation"]["kind"] for h in json.load(sys.stdin)["items"]]
if kinds != ["DeviceCommissioning"]: raise SystemExit("expected the one delivered commissioning, got %s" % kinds)'
  printf 'commission-settle: dispatch disabled again; only the commissioning was delivered\n'
  ;;
 await-delivery)
  for _ in $(seq 1 120); do
   names=$(operation_handoffs | awk '{print $1}')
   [[ -z $names ]] || break
   sleep 1
  done
  [[ -n $names ]] || { echo 'Karmada did not deliver retained intent' >&2; exit 1; }
  [[ $(wc -w <<<"$names") -eq 1 ]] || { echo 'more than one delivered assignment' >&2; exit 1; }
  printf '%s\n' "$names" > "$state/install-handoff"
  # With dispatch off the site reports the handoff and runs nothing: two
  # report passes later it has journaled no step and published no result.
  sleep 25
  [[ -z $(local_phase) ]] || { echo 'cell result existed before dispatch' >&2; exit 1; }
  [[ $(sitectl store --device "$device" | python3 -c 'import json,sys; print(len(json.load(sys.stdin)["journal"]))') == 0 ]] || { echo 'the site journaled a step before dispatch' >&2; exit 1; }
  printf 'delivery: Karmada delivered exactly one retained assignment; the site ran nothing before dispatch\n'
  ;;
 partition)
  # Consumer A's API is Flux-managed: suspend its Kustomization, then stop it.
  suspend milo-consumer-a true
  platform -n milo-consumer-a scale deployment/milo-apiserver --replicas=0 >/dev/null
  platform -n milo-consumer-a wait --for=delete pod -l app.kubernetes.io/name=milo-apiserver --timeout=120s >/dev/null
  python3 hack/multiplane/fault_guard.py record "$state" platform-admin.yaml kustomization milo-consumer-a milo-consumer-a milo-apiserver flux-partition
  docker pause "$prefix-hub-control-plane" >/dev/null
  printf 'partition: consumer-a API stopped (its Flux Kustomization suspended) and hub paused before the site runs the install\n'
  ;;
 dispatch)
  # Dispatch is a source revision, reconciled by the cell's own Flux from the
  # registry while the hub is paused; the site process then runs the
  # delivered assignment.
  flux publish "$state" --revision "$(next_revision)" --site dispatch --purpose 'enable dispatch' --cluster cell --timeout 600 >/dev/null
  dispatching true || { echo 'dispatch revision not applied' >&2; exit 1; }
  printf 'dispatch: cell Flux applied the dispatch revision; the site process runs the delivered handoff with no hub access\n'
  ;;
 resume-topology)
  # A resumed run: bring this run's stopped or paused topology back, the
  # registry first, then wait for every API, Flux and the site before the
  # coordinator restarts.
  for suffix in registry platform-control-plane hub-control-plane cell-control-plane; do
   name="$prefix-$suffix"
   docker inspect "$name" >/dev/null 2>&1 || { echo "retained container missing: $name" >&2; exit 1; }
   [[ $(docker inspect -f '{{.State.Paused}}' "$name") != true ]] || docker unpause "$name" >/dev/null
   [[ $(docker inspect -f '{{.State.Running}}' "$name") == true ]] || docker start "$name" >/dev/null
  done
  # Set the inotify limit again only if stop.sh restored it.
  python3 hack/multiplane/sysctl.py "$state" resume >/dev/null
  for config in platform-admin.yaml host.yaml cell-admin.yaml; do wait_api "$state/$config"; done
  k "$state/host.yaml" -n karmada-system wait --for=condition=Available deployment --all --timeout=300s >/dev/null
  site wait --for=condition=Available deployment/fleet-site --timeout=300s >/dev/null
  for config in "$state"/*/bootstrap.json; do [[ ! -f $config ]] || wait_api "$config"; done
  flux wait "$state" --cluster platform --cluster hub --cluster cell --timeout 600 >/dev/null
  bash hack/multiplane/coordinator.sh start "$state" >/dev/null
  printf 'resume-topology: retained containers running; every API, Flux and the site available; coordinator restarted\n'
  ;;
 complete)
  # The site process runs the one install to completion and publishes its
  # result on the handoff.
  name=$(cat "$state/install-handoff")
  py await-complete "$state" "$name"
  py record-complete "$state" "$name"
  printf 'complete: the site process completed the install and published Succeeded\n'
  ;;
 partition-readiness)
  # The platform's root sync must apply r3 (pushed during the partition) with
  # consumer A still suspended, and the suspension must survive it unchanged.
  flux wait "$state" --cluster platform --timeout 300 >/dev/null
  rev=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))[-1]["fluxRevision"])' "$state/flux-revisions.json")
  python3 hack/multiplane/fault_guard.py check "$state" platform-admin.yaml kustomization milo-consumer-a milo-consumer-a milo-apiserver flux-partition "$rev"
  # Resuming hands ownership back: Flux, not the harness, restores replicas.
  suspend milo-consumer-a false
  platform -n flux-system annotate --overwrite kustomization/milo-consumer-a "reconcile.fluxcd.io/requestedAt=$(date +%s)" >/dev/null
  platform -n milo-consumer-a wait --for=jsonpath='{.status.availableReplicas}'=1 deployment/milo-apiserver --timeout=240s >/dev/null
  wait_api "$state/consumer-a/bootstrap.json"
  ready=$(k "$state/consumer-a/management-project.json" -n default get machine allocation -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')
  [[ $ready == False ]] || { echo 'Public readiness advanced during partition' >&2; exit 1; }
  name=$(cat "$state/install-handoff")
  [[ $(cell -n "$ns" get machineallocationhandoff "$name" -o jsonpath='{.status.observation.result.phase}') == Succeeded ]] || { echo 'install not Succeeded at the cell' >&2; exit 1; }
  printf 'PXE succeeded cell-locally while hub/consumer disconnected; public Ready stayed False; Flux restored consumer-a\n'
  ;;
 heal)
  # The cell is left running: its site process holds the install's result
  # in memory until the hub reads it.
  docker unpause "$prefix-hub-control-plane" >/dev/null
  docker restart --timeout 30 "$prefix-hub-control-plane" >/dev/null
  wait_api "$state/host.yaml"
  k "$state/host.yaml" -n karmada-system wait --for=condition=Available deployment --all --timeout=300s >/dev/null
  # Restarted Flux on the hub catches up with the dispatch revision.
  flux wait "$state" --cluster hub --cluster cell --cluster platform --timeout 600 >/dev/null
  printf 'heal: hub API restarted; Karmada available; Flux on every cluster Ready at the current revision\n'
  ;;
 delivery-faults)
  # Cell-local delivery faults injected with cell bootstrap credentials: a
  # duplicate the API refuses, an assignment naming another cell, and a
  # replay of an admitted operation below the Device's stored fence. The
  # site process refuses each delivered one before any effect.
  before=$(journal_digest)
  audit_mark
  py delivery-faults "$state" create
  # Three report passes: the site has seen and refused each handoff.
  sleep 35
  after=$(journal_digest)
  [[ $before == "$after" ]] || { echo 'site store changed during delivery faults' >&2; exit 1; }
  audit_unchanged
  py delivery-faults "$state" verify
  py delivery-faults "$state" delete
  printf 'delivery-faults: duplicate refused by the API; the site refused the wrong-cell, stale-fence and device-mismatch deliveries before effects; site store unchanged\n'
  ;;
 release-status-b)
  # The customer deleted Machine B; its release removed the finalizer last.
  r=$(k "$state/consumer-b/management-project.json" -n default get machine allocation 2>&1 || true)
  [[ $r == *NotFound* ]] || { echo "deleted consumer-b Machine remains: $r" >&2; exit 1; }
  printf 'release-status-b: consumer-b Machine deleted after its release finished\n'
  ;;
 release-status-a)
  # Released claims must not keep public readiness or an installation reference.
  project=consumer-a
  v=$(k "$state/$project/management-project.json" -n default get machine allocation -o jsonpath='{.status.phase}/{.status.conditions[?(@.type=="Bound")].status}/{.status.conditions[?(@.type=="Ready")].status}/{.status.currentInstallationRef.name}/{.metadata.finalizers}')
  [[ $v == Released/False/False// ]] || { echo "released $project Machine phase/Bound/Ready/currentInstallationRef/finalizers: $v" >&2; exit 1; }
  if [[ $step == release-status-a ]]; then
   # The referenced Installation is retired through the real Milo API status subresource.
   i=$(k "$state/$project/management-project.json" -n default get installation debian-pxe -o jsonpath='{.status.phase}/{.status.conditions[?(@.type=="Ready")].status}')
   [[ $i == Released/False ]] || { echo "released $project Installation phase/Ready: $i" >&2; exit 1; }
  fi
  printf '%s: %s Machine Released, Bound False, Ready False, no current installation, no finalizer%s\n' "$step" "$project" "$([[ $step == release-status-a ]] && echo '; Installation Released, Ready False')"
  ;;
 reuse-status)
  b=$(k "$state/consumer-b/management-project.json" -n default get machine allocation -o jsonpath='{.status.phase}/{.status.conditions[?(@.type=="Bound")].status}')
  [[ $b == Bound/True ]] || { echo "reused consumer-b status: $b" >&2; exit 1; }
  printf 'reuse-status: consumer-b Bound after the verified wipe\n'
  ;;
 wrong-location)
  # Runs after both releases, so capacity is free: denial cannot be
  # explained by contention. The customer recreates its request elsewhere.
  before_custody=$(custody_digest); before_journal=$(journal_digest)
  customer="$state/consumer-a/customer-project.json"
  k "$customer" -n default delete machine allocation --wait --timeout=60s >/dev/null
  k "$customer" -n default create -f - >/dev/null <<'JSON'
{"apiVersion":"metal.datumapis.com/v1alpha1","kind":"Machine","metadata":{"name":"allocation","namespace":"default"},"spec":{"machineClassRef":{"name":"local-class"},"machineProfileRef":{"name":"local-profile"},"locationRef":{"name":"remote-elsewhere"}}}
JSON
  set +e
  "$host" allocate --config "$state/acceptance.json" > "$state/wrong-location.out" 2> "$state/wrong-location.err"
  code=$?
  set -e
  [[ $code -ne 0 ]] || { echo 'wrong-location Machine was allocated' >&2; exit 1; }
  grep -q 'not served by the configured cell' "$state/wrong-location.err" || { echo "allocation failed for another reason: $(tail -c 300 "$state/wrong-location.err")" >&2; exit 1; }
  after_custody=$(custody_digest); after_journal=$(journal_digest)
  [[ $before_custody == "$after_custody" ]] || { echo 'custody changed during wrong-location attempt' >&2; exit 1; }
  [[ $before_journal == "$after_journal" ]] || { echo 'site store changed during wrong-location attempt' >&2; exit 1; }
  k "$state/consumer-a/management-project.json" -n default get machine allocation -o json > "$state/wrong-location-machine.json"
  python3 - "$state" "$code" "$before_custody" <<'PY'
import json,sys,pathlib,datetime
m=json.loads((pathlib.Path(sys.argv[1])/'wrong-location-machine.json').read_text())
if m['metadata'].get('finalizers') or m.get('status'): raise SystemExit('wrong-location Machine gained finalizers or status')
record={'observedAt':datetime.datetime.now(datetime.timezone.utc).isoformat(),'requestedLocation':m['spec']['locationRef']['name'],'servedLocation':'local',
 'capacityFree':True,'exitCode':int(sys.argv[2]),'error':'ErrLocationNotServed','custodyUnchanged':True,'custodyRecords':int(sys.argv[3].split()[0]),
 'siteStoreUnchanged':True,'machineFinalizers':[],'machineStatus':None}
(pathlib.Path(sys.argv[1])/'evidence'/'wrong-location.json').write_text(json.dumps(record,indent=2,sort_keys=True)+'\n')
PY
  printf 'wrong-location: denied before allocation with free capacity; custody and site store unchanged\n'
  ;;
 boot-denials)
  # The site process probes its own boot listener through the boot Service,
  # the path firmware uses, for every closed admission in its store. The
  # origin comes from the Flux-owned Service.
  origin="http://$(site get service fleet-site-boot -o jsonpath='{.spec.clusterIP}'):8080"
  if [[ $(cat "$state/site-provider" 2>/dev/null) == redfish ]]; then
   # Redfish mode also probes the never-allocated target B's MAC.
   sitectl boot-denials --origin "$origin" --extra-mac 52:54:00:77:01:0b > "$state/boot-denials.txt"
  else
   sitectl boot-denials --origin "$origin" > "$state/boot-denials.txt"
  fi
  grep -q '^PASS ' "$state/boot-denials.txt" || { echo 'closed-boot probe failed' >&2; exit 1; }
  printf 'boot-denials: %s through the boot Service\n' "$(cat "$state/boot-denials.txt")"
  ;;
 flux-final)
  # Every cluster converged on the last revision with nothing suspended.
  flux wait "$state" --cluster platform --cluster hub --cluster cell --timeout 600 >/dev/null
  python3 - "$state" <<'PY'
import json, pathlib, subprocess, sys
s = pathlib.Path(sys.argv[1])
for c, cfg in (('platform', 'platform-admin.yaml'), ('hub', 'host.yaml'), ('cell', 'cell-admin.yaml')):
    items = json.loads(subprocess.check_output(['kubectl', '--kubeconfig', str(s / cfg), 'get', 'kustomizations,helmreleases', '-A', '-o', 'json']))['items']
    held = [i['metadata']['name'] for i in items if i['spec'].get('suspend')]
    if held:
        raise SystemExit('%s still suspended: %s' % (c, held))
PY
  flux record "$state" --cluster platform --cluster hub --cluster cell --name final >/dev/null
  flux ownership "$state" --name final >/dev/null
  printf 'flux-final: platform, hub and cell Ready at the final revision with nothing suspended; one writer per site object\n'
  ;;
 *) echo "unknown step: $step" >&2; exit 64 ;;
esac
