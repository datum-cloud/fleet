#!/usr/bin/env bash
# Ordered Redfish-mode acceptance phases (run.sh --redfish). The same
# allocator, installation, Karmada and Flux path as acceptance.sh; the
# site process drives lab targets only through the DMTF Redfish emulator.
# Each phase is bounded and recorded; the first failure stops the run.
# The GitOps behavior scenarios that test packaging run in their own suite,
# flux-qualification.sh.
set -euo pipefail
umask 077
state=${1:?private state directory}
export DOCKER_CONTEXT=${FLEET_MULTIPLANE_DOCKER_CONTEXT:-colima-fleet-acceptance-tcg} FLEET_SITE_PROVIDER=redfish
host="$state/fleet-multiplane-host"
ph() { python3 hack/multiplane/harness.py phase --state "$state" --name "$1" --timeout "$2" --echo -- "${@:3}"; }
step() { ph "$1" "$2" bash hack/multiplane/steps.sh "$1" "$state"; }
rf() { ph "redfish-$1" "$2" python3 hack/multiplane/redfish_steps.py "$1" "$state"; }
# Scenario group (docs/operations/multiplane.md#ci-mode). Every group runs the
# ungated scenarios and each gated block below that names it;
# all runs every block.
group=${FLEET_MULTIPLANE_GROUP:-all}
runs() { [[ $group == all || $group == "$1" ]]; }
# Synchronized lab DHCP: sample IPAM's claims and allocations for the whole
# run, so dhcp-synced can show what IPAM held during each boot. The sampler
# stops when this script exits.
if [[ ${FLEET_LAB_DHCP:-static} == synced ]] && runs release; then
 python3 hack/multiplane/redfish_steps.py ipam-watch "$state" >/dev/null 2>&1 &
 watcher=$!
 trap 'kill "$watcher" 2>/dev/null || true' EXIT
fi

ph rbac 600 python3 hack/multiplane/verify-rbac.py "$state"
ph custody-crd-rules 600 python3 hack/multiplane/custody_crd_rules.py "$state"
step import-inert 300
step staff-access 120
rf baseline 300
rf discovery-faults 600
step commission-dispatch 900
ph commission 1500 "$host" commission --config "$state/acceptance.json"
rf commission-mark 120
step commission-settle 900
ph allocate 900 "$host" allocate --config "$state/acceptance.json"
step verify-contention 120
step tenant-isolation 300
ph admit-install 900 "$host" admit-install --config "$state/acceptance.json"
step await-delivery 300
step partition 300
step dispatch 900
step complete 2400
step partition-readiness 900
step heal 1200
ph install 900 "$host" install --config "$state/acceptance.json"
ph install-repeat 900 "$host" install --config "$state/acceptance.json"
# The libvirt sequence's release scenarios, with consumer A's ordinary release
# wipe checked as soon as it ends. Then a later cycle of the same server:
# consumer B's new Machine is allocated and installed, its release is stranded
# by wipes the site refuses, and a staff DeviceReleaseRecovery wipes and
# releases the server (recovery_steps.py).
if runs release; then
 ph reflection-faults 900 python3 hack/multiplane/reflection-faults.py "$state"
 ph release 2400 "$host" release --config "$state/acceptance.json"
 ph release-wiped 300 python3 hack/multiplane/recovery_steps.py released "$state"
 step release-status-a 120
 ph reuse 900 "$host" reuse --config "$state/acceptance.json"
 step reuse-status 120
 step delivery-faults 900
 step deadline-admit 1200
 step machine-delete 300
 step deadline-failed 1500
 ph release-b 2400 "$host" release-b --config "$state/acceptance.json"
 step deadline-released 300
 step release-status-b 120
 step wrong-location 300
 step boot-denials 300
 ph recycle-machine 300 python3 hack/multiplane/recovery_steps.py machine "$state"
 ph reallocate-b 900 "$host" reallocate-b --config "$state/acceptance.json"
 ph install-b 900 "$host" install-b --config "$state/acceptance.json"
 ph release-strand 1800 python3 hack/multiplane/recovery_steps.py strand "$state"
 ph release-recovery-stale 300 python3 hack/multiplane/recovery_steps.py stale "$state"
 ph release-recovery 2400 python3 hack/multiplane/recovery_steps.py recover "$state"
 ph release-recovered 600 "$host" release-b --config "$state/acceptance.json"
fi
# Synchronized lab DHCP (run.sh --synced-dhcp): every boot of the release group
# took its reservation from its own IPAM claim, and Kea served it only while the
# boot was open.
if runs release && [[ ${FLEET_LAB_DHCP:-static} == synced ]]; then rf dhcp-synced 300; fi
step flux-final 900
rf isolation 600
ph evidence 600 python3 hack/multiplane/evidence.py "$state"
