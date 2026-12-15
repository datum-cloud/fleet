#!/usr/bin/env bash
# Site image publication and post-reconcile checks for the selected cell.
#   site.sh push STATE    push the built site image to the run registry; record its digest
#   site.sh check STATE   after Flux applied the site layers: the site Pod Available
#                         and Flux-owned, no volume claim, dispatch disabled
# Installs nothing: the site base and the site services are reconciled by the
# cell's Flux (config/multiplane/clusters).
set -euo pipefail
umask 077
step=${1:?step required}
state=${2:?private state directory required}
prefix=$(cat "$state/prefix")
[[ $prefix =~ ^fleet-mp-[a-f0-9]{8}$ ]] || { echo "unexpected prefix" >&2; exit 1; }
export DOCKER_CONTEXT=${FLEET_MULTIPLANE_DOCKER_CONTEXT:-colima-fleet-acceptance-tcg}
cell="$state/cell-admin.yaml"
provider=$(cat "$state/site-provider" 2>/dev/null || echo libvirt)
k() { kubectl --kubeconfig "$cell" --request-timeout=30s "$@"; }

case "$step" in
 push)
  port=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["registryPort"])' "$state/gitops-environment.json")
  docker tag "$prefix-site-image" "127.0.0.1:$port/fleet-site:$prefix" >/dev/null
  docker push "127.0.0.1:$port/fleet-site:$prefix" >/dev/null
  digest=$(docker image inspect "127.0.0.1:$port/fleet-site:$prefix" --format '{{range .RepoDigests}}{{println .}}{{end}}' | grep "^127.0.0.1:$port/fleet-site@" | cut -d@ -f2)
  [[ $digest =~ ^sha256:[a-f0-9]{64}$ ]] || { echo "no registry digest for the site image" >&2; exit 1; }
  python3 - "$state" "$prefix" "$digest" <<'PY'
import json, pathlib, sys
s, prefix, digest = pathlib.Path(sys.argv[1]), sys.argv[2], sys.argv[3]
env = json.loads((s / 'gitops-environment.json').read_text())
env['siteImage'] = '%s-registry:5000/fleet-site@%s' % (prefix, digest)
env['siteImageDigest'] = digest
(s / 'gitops-environment.json').write_text(json.dumps(env, indent=2) + '\n')
PY
  printf 'site image: pushed to the run registry as fleet-site@%s; the cell pulls it by digest\n' "$digest"
  if [[ $provider == redfish ]]; then
   docker tag "$prefix-bmc-image" "127.0.0.1:$port/fleet-bmc:$prefix" >/dev/null
   docker push "127.0.0.1:$port/fleet-bmc:$prefix" >/dev/null
   bmc=$(docker image inspect "127.0.0.1:$port/fleet-bmc:$prefix" --format '{{range .RepoDigests}}{{println .}}{{end}}' | grep "^127.0.0.1:$port/fleet-bmc@" | cut -d@ -f2)
   [[ $bmc =~ ^sha256:[a-f0-9]{64}$ ]] || { echo "no registry digest for the BMC image" >&2; exit 1; }
   python3 - "$state" "$prefix" "$bmc" <<'PY'
import json, pathlib, sys
s, prefix, digest = pathlib.Path(sys.argv[1]), sys.argv[2], sys.argv[3]
env = json.loads((s / 'gitops-environment.json').read_text())
env['bmcImage'] = '%s-registry:5000/fleet-bmc@%s' % (prefix, digest)
env['bmcImageDigest'] = digest
(s / 'gitops-environment.json').write_text(json.dumps(env, indent=2) + '\n')
PY
   printf 'bmc image: pushed the DMTF emulator lab BMC as fleet-bmc@%s\n' "$bmc"
  fi
  ;;
 check)
  for _ in $(seq 1 120); do k -n fleet-site get deployment fleet-site >/dev/null 2>&1 && break; sleep 2; done
  k -n fleet-site wait --for=condition=Available deployment/fleet-site --timeout=300s >/dev/null
  [[ -z $(k -n fleet-site get jobs,persistentvolumeclaims -o name) ]] || { echo 'the site holds a Job or claims a volume' >&2; exit 1; }
  want=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["siteImage"])' "$state/gitops-environment.json")
  image() { k -n fleet-site get deployment fleet-site -o jsonpath="{.spec.template.spec.containers[?(@.name==\"$1\")].image}"; }
  for c in site libvirt; do
   [[ $(image "$c") == "$want" ]] || { echo "the $c container runs $(image "$c"), not the published digest" >&2; exit 1; }
  done
  if [[ $provider == redfish ]]; then
   bmc=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["bmcImage"])' "$state/gitops-environment.json")
   [[ $(image bmc) == "$bmc" ]] || { echo 'the BMC container does not run the published digest' >&2; exit 1; }
  fi
  owner=$(k -n fleet-site get deployment fleet-site -o jsonpath='{.metadata.labels.kustomize\.toolkit\.fluxcd\.io/name}')
  [[ $owner == fleet-site-services ]] || { echo 'the site Deployment is not owned by the Flux services layer' >&2; exit 1; }
  kinds=$(k -n fleet-site get deployment fleet-site -o json | python3 -c 'import json,sys; print(" ".join(sorted({k for v in json.load(sys.stdin)["spec"]["template"]["spec"]["volumes"] for k in v if k != "name"})))')
  for kind in $kinds; do
   [[ $kind == emptyDir || $kind == configMap || $kind == secret || $kind == projected ]] || { echo "the site Pod uses a $kind volume" >&2; exit 1; }
  done
  [[ $(k -n fleet-site exec deploy/fleet-site -c site -- cat /etc/fleet-site-delivery/dispatch) == false ]] || { echo 'dispatch is not disabled' >&2; exit 1; }
  [[ $(k -n fleet-site get service fleet-site-boot -o jsonpath='{.spec.clusterIP}') == "$(python3 -c 'import sys; sys.path.insert(0, "hack/multiplane"); import flux; print(flux.BOOT_SERVICE_IP)')" ]] || { echo 'boot Service is not at its fixed ClusterIP' >&2; exit 1; }
  printf 'site: the Flux-owned site Pod is Available from the digest-pinned image; boot Service at its fixed ClusterIP; no Job and no volume claim; dispatch disabled\n'
  ;;
 *) echo "unknown step: $step" >&2; exit 64 ;;
esac
