#!/usr/bin/env bash
# Ordered virtual media acceptance phases (run.sh --redfish --virtual-media).
# The same allocator, Karmada and Flux path as acceptance-redfish.sh; the
# site process delivers the installer as virtual media through the lab BMC's
# Redfish VirtualMedia and the central media service, and the installed OS
# posts its report there at first boot. Each phase is bounded and recorded;
# the first failure stops the run.
set -euo pipefail
umask 077
state=${1:?private state directory}
export DOCKER_CONTEXT=${FLEET_MULTIPLANE_DOCKER_CONTEXT:-colima-fleet-acceptance-tcg} FLEET_SITE_PROVIDER=redfish
host="$state/fleet-multiplane-host"
ph() { python3 hack/multiplane/harness.py phase --state "$state" --name "$1" --timeout "$2" --echo -- "${@:3}"; }
step() { ph "$1" "$2" bash hack/multiplane/steps.sh "$1" "$state"; }
rf() { ph "redfish-$1" "$2" python3 hack/multiplane/redfish_steps.py "$1" "$state"; }
md() { ph "media-$1" "$2" python3 hack/multiplane/media_steps.py "$1" "$state"; }
run() { ph "$1" "$2" "$host" "$1" --config "$state/acceptance.json"; }
# The next source revision after every one published so far.
next_revision() { python3 -c 'import json,sys; print(max(r["revision"] for r in json.load(open(sys.argv[1]))) + 1)' "$state/flux-revisions.json"; }

ph rbac 600 python3 hack/multiplane/verify-rbac.py "$state"
rf baseline 300
# Capacity is offered only after a passed commissioning, as in the Redfish
# suite: one revision enables dispatch for it, and the next disables it.
step commission-dispatch 900
ph commission 1500 "$host" commission --config "$state/acceptance.json"
rf commission-mark 120
step commission-settle 900
run allocate 900
# The cell declares network boot only: a virtual media installation is
# refused at admission and nothing is delivered.
run media-not-offered 600
ph media-central 300 bash hack/multiplane/media-central.sh start "$state"
# The operator adds virtual media to the site enrollment as a revision; the
# coordinator reads it from the cell's report, with no restart.
md offer 900
run media-offered 600
# An installer download by tag, not digest, is refused at admission.
run media-unpinned 600
# Dispatch is a source revision the cell's Flux reconciles, as in the
# Redfish suite; the site process then runs each delivered operation.
ph dispatch 900 python3 hack/multiplane/flux.py publish "$state" --revision "$(next_revision)" --site dispatch --purpose 'enable dispatch' --cluster cell --timeout 600
# The first install's report carries another token: it fails.
md arm-corrupt-token 120
run media-install-unreported 3000
md failed-report 300
# The second install's config medium gains a download the operation never
# pinned: its report names it, and it fails.
md arm-add-download 120
run media-install-download 3000
md failed-download 300
# The third install loses an eject response: it fails.
md arm-lost-eject 120
run media-install-lost 3000
md failed-eject 300
# The fourth install succeeds and proves release. Its OS
# first posts the right token from another address in the site's ranges,
# which is refused; only its IPAM address may report.
md arm-stray-source 120
run media-install 3000
md stray-address 300
md release-proof 300
md stale-fence 120
md evidence 600
