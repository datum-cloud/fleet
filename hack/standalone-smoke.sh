#!/bin/sh
set -eu

context=${KUBECTL_CONTEXT:-kind-fleet-core}
cluster=${KIND_CLUSTER:-fleet-core}
expected_context="kind-$cluster"
if [ "$context" != "$expected_context" ] && [ "${ALLOW_KIND_CONTEXT_ALIAS:-}" != "true" ]; then
  echo "KUBECTL_CONTEXT must be $expected_context (set ALLOW_KIND_CONTEXT_ALIAS=true only for an alias of the same kind cluster)" >&2
  exit 1
fi

kind_kubeconfig=$(mktemp)
rendered=$(mktemp)
relay_pki=$(mktemp -d)
trap 'rm -f "$kind_kubeconfig" "$rendered"; rm -rf "$relay_pki"' EXIT
source_id=$(./hack/standalone-source-id.sh)
simulator_image="fleet-simulator:standalone-$source_id"
smoke_image="fleet-standalone-smoke:standalone-$source_id"

kind get kubeconfig --name "$cluster" >"$kind_kubeconfig"
kind_server=$(kubectl --kubeconfig "$kind_kubeconfig" config view --minify -o jsonpath='{.clusters[0].cluster.server}')
context_server=$(kubectl --context "$context" config view --minify -o jsonpath='{.clusters[0].cluster.server}')
if [ "$kind_server" != "$context_server" ]; then
  echo "context $context does not target kind cluster $cluster" >&2
  exit 1
fi

# Refuse every known production manager name before creating or changing any
# object. Namespaces are intentionally not assumed: a manager in any namespace
# could race the synthetic sole writer and invalidate the result.
manager_deployments=$(kubectl --context "$context" get deployments -A \
  -o 'custom-columns=NAMESPACE:.metadata.namespace,NAME:.metadata.name' --no-headers)
while read -r manager_namespace manager_name; do
  case "$manager_name" in
    fleet-manager|fleet-milo-manager)
      echo "manager deployment $manager_namespace/$manager_name already exists; use a fresh dedicated kind cluster" >&2
      exit 1
      ;;
  esac
done <<EOF
$manager_deployments
EOF

for namespace in fleet-system fleet-provider fleet-project-a fleet-project-b fleet-bmc-session-relay; do
  if kubectl --context "$context" get namespace "$namespace" >/dev/null 2>&1; then
    echo "fixed namespace $namespace already exists; use a fresh dedicated kind cluster" >&2
    exit 1
  fi
done
for crd in installations machineallocations machinecapacities machineclasses machineprofiles machines machinemanagementsessions; do
  if kubectl --context "$context" get crd "$crd.metal.datumapis.com" >/dev/null 2>&1; then
    echo "fixed Fleet CRD $crd already exists; use a fresh dedicated kind cluster" >&2
    exit 1
  fi
done
for crd in machineofferings machineofferingassignments; do
  if kubectl --context "$context" get crd "$crd.provider.metal.datumapis.com" >/dev/null 2>&1; then
    echo "fixed Fleet CRD $crd already exists; use a fresh dedicated kind cluster" >&2
    exit 1
  fi
done
for crd in devices devicecustodies deviceinstallations devicewipes devicepoweroperations devicecommissionings devicecommissioningplans devicecommissioningplanapprovals devicediskwipes devicebmcresets devicemanagementsessions cleaningpolicies sealedpayloads serverstatuses; do
  if kubectl --context "$context" get crd "$crd.fleet.datumapis.com" >/dev/null 2>&1; then
    echo "fixed Fleet CRD $crd already exists; use a fresh dedicated kind cluster" >&2
    exit 1
  fi
done
for object in clusterrole/fleet-standalone-fixture-reader clusterrolebinding/fleet-standalone-fixture-reader clusterrole/fleet-custody-coordinator-devices clusterrolebinding/fleet-custody-coordinator-devices validatingadmissionpolicy/fleet-operation-creator validatingadmissionpolicybinding/fleet-operation-creator; do
  if kubectl --context "$context" get "$object" >/dev/null 2>&1; then
    echo "fixed cluster object $object already exists; use a fresh dedicated kind cluster" >&2
    exit 1
  fi
done
# The four required namespaces are absent, which also proves every fixed
# namespaced ServiceAccount, Role, binding, Secret, workload, Job, and fixture
# name is absent. No ownership label or ConfigMap is accepted as resume proof.

docker build -f build/simulator.Dockerfile -t "$simulator_image" .
docker build -f build/standalone-smoke.Dockerfile -t "$smoke_image" .
kind load docker-image --name "$cluster" "$simulator_image" "$smoke_image"
{
  kustomize build config/base/crd
  echo ---
  kustomize build config/components/inventory/crds
  echo ---
  kustomize build config/components/device-operations/crds
} >"$rendered"
kubectl --context "$context" apply -f "$rendered"
kubectl --context "$context" wait --for=condition=Established --timeout=60s -f "$rendered"
kustomize build config/standalone |
  sed -e "s#fleet-simulator:standalone-local#$simulator_image#g" -e "s#fleet-standalone-smoke:standalone-local#$smoke_image#g" >"$rendered"
if grep -q 'standalone-local' "$rendered"; then
  echo "local image placeholder remained in rendered workload" >&2
  exit 1
fi
kubectl --context "$context" apply -f "$rendered"
# The BMC session relay's serving certificate, made for this run only. The
# simulator site and the customer's connector trust it as their relay CA.
relay_host=fleet-bmc-session-relay.fleet-bmc-session-relay.svc
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 1 \
  -subj "/CN=$relay_host" -addext "subjectAltName=DNS:$relay_host" \
  -keyout "$relay_pki/tls.key" -out "$relay_pki/tls.crt" 2>/dev/null
kubectl --context "$context" -n fleet-bmc-session-relay create secret tls fleet-bmc-session-relay-tls \
  --cert="$relay_pki/tls.crt" --key="$relay_pki/tls.key"
kubectl --context "$context" -n fleet-system create configmap fleet-site-bmc-session-relay-ca \
  --from-file=ca.pem="$relay_pki/tls.crt"
kubectl --context "$context" -n fleet-bmc-session-relay rollout status deployment/fleet-bmc-session-relay --timeout=120s
kubectl --context "$context" -n fleet-system rollout status statefulset/fleet-simulator --timeout=120s
kubectl --context "$context" -n fleet-system rollout status deployment/fleet-custody-coordinator --timeout=120s
simulator_pod=$(kubectl --context "$context" -n fleet-system get pod -l app.kubernetes.io/name=fleet-simulator -o jsonpath='{.items[0].metadata.name}')
test "$(kubectl --context "$context" -n fleet-system get pod "$simulator_pod" -o jsonpath='{.spec.containers[0].image}')" = "$simulator_image"
test "$(kubectl --context "$context" -n fleet-system get pod "$simulator_pod" -o jsonpath='{.spec.containers[0].imagePullPolicy}')" = "Never"
test -n "$(kubectl --context "$context" -n fleet-system get pod "$simulator_pod" -o jsonpath='{.status.containerStatuses[0].imageID}')"

run_phase() {
  phase=$1
  run=$2
  timeout=${3:-120s}
  kubectl --context "$context" -n fleet-system create job --from="cronjob/fleet-smoke-$phase" "$run"
  if ! kubectl --context "$context" -n fleet-system wait --for=condition=complete "job/$run" --timeout="$timeout"; then
    kubectl --context "$context" -n fleet-system logs "job/$run" >&2 || true
    exit 1
  fi
  pod=$(kubectl --context "$context" -n fleet-system get pod -l "job-name=$run" -o jsonpath='{.items[0].metadata.name}')
  test "$(kubectl --context "$context" -n fleet-system get pod "$pod" -o jsonpath='{.spec.containers[0].image}')" = "$smoke_image"
  test "$(kubectl --context "$context" -n fleet-system get pod "$pod" -o jsonpath='{.spec.containers[0].imagePullPolicy}')" = "Never"
  test -n "$(kubectl --context "$context" -n fleet-system get pod "$pod" -o jsonpath='{.status.containerStatuses[0].imageID}')"
  kubectl --context "$context" -n fleet-system logs "job/$run"
}

# Commissioning, not a fixture, makes the server Prepared, Healthy and
# Available. The projector is the only status writer.
run_phase commission fleet-smoke-commission-run
test "$(kubectl --context "$context" -n fleet-provider get devicecommissionings -o jsonpath='{range .items[*]}{.status.phase}{"\n"}{end}')" = "Succeeded"
test "$(kubectl --context "$context" -n fleet-provider get machinecapacity central1-baremetal-01 -o jsonpath='{.status.conditions[?(@.type=="Available")].status}')" = "True"
test "$(kubectl --context "$context" auth can-i update machinecapacities/status --as=system:serviceaccount:fleet-system:fleet-standalone-smoke -n fleet-provider)" = "no"
test "$(kubectl --context "$context" auth can-i create devicecommissioningplanapprovals --as=system:serviceaccount:fleet-system:fleet-plan-author -n fleet-provider)" = "no"
# Power is Unknown after an operation that may have changed it, until
# discovery reads the server again. The simulator rediscovers each minute, so
# wait for a read after the commissioning finished before allocating.
finished=$(kubectl --context "$context" -n fleet-provider get devicecustody synthetic-device-central-01 -o jsonpath='{.spec.lastResult.finishedAt}')
test -n "$finished"
observed=
for _ in $(seq 1 75); do
  observed=$(kubectl --context "$context" -n fleet-provider get device synthetic-device-central-01 -o jsonpath='{.status.discovery.inventory.observedAt}')
  if [ "$observed" != "$finished" ] && [ "$(printf '%s\n%s\n' "$finished" "$observed" | sort | tail -n 1)" = "$observed" ]; then
    break
  fi
  sleep 2
done
if [ "$observed" = "$finished" ] || [ "$(printf '%s\n%s\n' "$finished" "$observed" | sort | tail -n 1)" != "$observed" ]; then
  echo "discovery did not read the server after commissioning finished" >&2
  exit 1
fi
run_phase allocate fleet-smoke-allocate-run
kubectl --context "$context" get machines -A
test "$(kubectl --context "$context" -n fleet-project-a get machine -o name)" = "machine.metal.datumapis.com/allocation"
test "$(kubectl --context "$context" -n fleet-project-b get machine -o name)" = "machine.metal.datumapis.com/allocation"
test "$(kubectl --context "$context" -n fleet-project-a get machine allocation -o jsonpath='{.status.phase}')" = "Ready"
test "$(kubectl --context "$context" -n fleet-project-b get machine allocation -o jsonpath='{.status.phase}')" = "Pending"
# Custody decided the contention: one allocation exists, and custody names it.
test "$(kubectl --context "$context" -n fleet-provider get machineallocations -o name | wc -l | tr -d ' ')" = "1"
winner=$(kubectl --context "$context" -n fleet-provider get machineallocations -o jsonpath='{.items[0].metadata.name}')
test "$(kubectl --context "$context" -n fleet-provider get devicecustody synthetic-device-central-01 -o jsonpath='{.spec.holder.type}/{.spec.holder.allocationRef.name}')" = "Allocation/$winner"
# Power comes only from the manager's power projector, which reads custody
# and fixture discovery.
test "$(kubectl --context "$context" -n fleet-project-a get machine allocation -o jsonpath='{.status.power.state}')" = "Off"
# Requested hardware is pinned from the exact profile for both claims,
# including the one still waiting for capacity.
for project in fleet-project-a fleet-project-b; do
  test "$(kubectl --context "$context" -n "$project" get machine allocation -o jsonpath='{.status.requestedHardware.cpu.cores}/{.status.requestedHardware.memory.capacity}')" = "24/128Gi"
done

run_phase install fleet-smoke-install-run
kubectl --context "$context" -n fleet-system rollout restart statefulset/fleet-simulator
kubectl --context "$context" -n fleet-system rollout status statefulset/fleet-simulator --timeout=120s
run_phase install fleet-smoke-install-recovery-run
kubectl --context "$context" -n fleet-project-a get installations,machines
test "$(kubectl --context "$context" -n fleet-project-a get installation debian-12 -o jsonpath='{.status.phase}')" = "Ready"
test "$(kubectl --context "$context" -n fleet-project-a get machine allocation -o jsonpath='{.status.currentInstallationRef.name}')" = "debian-12"
# The install resolved the published image to its pinned digest, and the
# simulated installer verified exactly the admitted bootstrap data: its
# evidence names the operation's salted digest.
test "$(kubectl --context "$context" -n fleet-project-a get installation debian-12 -o jsonpath='{.status.resolvedImage.digest}')" = "$(kubectl --context "$context" -n fleet-provider get machineimage debian-12 -o jsonpath='{.spec.definition.digest}')"
bootstrap_op=$(kubectl --context "$context" -n fleet-provider get deviceinstallations -o jsonpath='{range .items[?(@.spec.bootstrap)]}{.metadata.name}{"\n"}{end}')
test "$(printf '%s\n' "$bootstrap_op" | grep -c .)" = "1"
bootstrap_digest=$(kubectl --context "$context" -n fleet-provider get deviceinstallation "$bootstrap_op" -o jsonpath='{.spec.bootstrap.digest}')
test -n "$bootstrap_digest"
test "$(kubectl --context "$context" -n fleet-provider get deviceinstallation "$bootstrap_op" -o jsonpath='{.status.evidence.installerVerifiedBootstrap}')" = "$bootstrap_digest"
# The coordinator deletes the sealed copy once the operation ended.
payloads=1
for _ in $(seq 1 60); do
  payloads=$(kubectl --context "$context" -n fleet-provider get sealedpayloads -o name | grep -c . || true)
  [ "$payloads" = "0" ] && break
  sleep 1
done
test "$payloads" = "0"

run_phase reinstall fleet-smoke-reinstall-run
kubectl --context "$context" -n fleet-system rollout restart statefulset/fleet-simulator
kubectl --context "$context" -n fleet-system rollout status statefulset/fleet-simulator --timeout=120s
run_phase reinstall fleet-smoke-reinstall-recovery-run
test "$(kubectl --context "$context" -n fleet-project-a get installation debian-12-reinstall -o jsonpath='{.status.phase}')" = "Ready"
test "$(kubectl --context "$context" -n fleet-project-a get machine allocation -o jsonpath='{.status.currentInstallationRef.name}')" = "debian-12-reinstall"
test "$(kubectl --context "$context" -n fleet-project-b get machine allocation -o jsonpath='{.status.phase}')" = "Pending"

for project in fleet-project-a fleet-project-b; do
  subject="system:serviceaccount:$project:default"
  for resource in devicecustodies deviceinstallations devicewipes devicepoweroperations devicecommissionings devicecommissioningplans devicecommissioningplanapprovals devicediskwipes devicebmcresets devicemanagementsessions machineallocations sealedpayloads; do
    for verb in get list watch create update patch delete; do
      if [ "$(kubectl --context "$context" auth can-i "$verb" "$resource" --as="$subject" -n fleet-provider)" != "no" ]; then
        echo "$subject unexpectedly has $verb access to $resource" >&2
        exit 1
      fi
    done
  done
  for secret in fleet-simulator-runtime fleet-custody-coordinator-token fleet-release-controller-token fleet-capacity-projector-token fleet-plan-author-token fleet-commissioning-operator-token; do
    if [ "$(kubectl --context "$context" auth can-i get "secret/$secret" --as="$subject" -n fleet-system)" != "no" ]; then
      echo "$subject unexpectedly has access to $secret" >&2
      exit 1
    fi
  done
done
# Only the custody coordinator writes custody; the Metal provider only reads it.
provider_subject=system:serviceaccount:fleet-system:fleet-standalone-smoke
test "$(kubectl --context "$context" auth can-i update devicecustodies --as="$provider_subject" -n fleet-provider)" = "no"
test "$(kubectl --context "$context" auth can-i create devicewipes --as="$provider_subject" -n fleet-provider)" = "no"
test "$(kubectl --context "$context" auth can-i create deviceinstallations --as=system:serviceaccount:fleet-system:fleet-release-controller -n fleet-provider)" = "no"
# Only the coordinator reads the sealed store. The Metal provider may only
# create a payload, and the release controller may do nothing with one.
for verb in get list watch; do
  test "$(kubectl --context "$context" auth can-i "$verb" sealedpayloads --as="$provider_subject" -n fleet-provider)" = "no"
  test "$(kubectl --context "$context" auth can-i "$verb" sealedpayloads --as=system:serviceaccount:fleet-system:fleet-release-controller -n fleet-provider)" = "no"
  test "$(kubectl --context "$context" auth can-i "$verb" sealedpayloads --as=system:serviceaccount:fleet-system:fleet-custody-coordinator -n fleet-provider)" = "yes"
done
test "$(kubectl --context "$context" auth can-i create sealedpayloads --as="$provider_subject" -n fleet-provider)" = "yes"
smoke_subject=system:serviceaccount:fleet-system:fleet-standalone-smoke
test "$(kubectl --context "$context" auth can-i get machine/other-machine --as="$smoke_subject" -n fleet-provider)" = "no"
test "$(kubectl --context "$context" auth can-i update machineclass/standard-metal --as="$smoke_subject")" = "no"
test "$(kubectl --context "$context" auth can-i update machineprofile/general-purpose-24c-128g --as="$smoke_subject")" = "no"

# A customer opens a Boot session on project A's Machine with the real
# connector, power cycles the server and sets a one-time network boot through
# Redfish, then deletes the Machine while the session serves. The phase
# checks the simulated BMC saw both commands, the account service is refused,
# the release stops the session, the next command is refused, the customer's
# session records the result, and the release's wipe waits for it.
run_phase session fleet-smoke-session-run 420s
session_op=$(kubectl --context "$context" -n fleet-provider get devicemanagementsessions -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
test "$(printf '%s\n' "$session_op" | grep -c .)" = "1"
test "$(kubectl --context "$context" -n fleet-provider get devicemanagementsession "$session_op" -o jsonpath='{.status.phase}/{.status.reason}')" = "Succeeded/Stopped"
test "$(kubectl --context "$context" -n fleet-provider get devicemanagementsession "$session_op" -o jsonpath='{range .status.evidence.commands[*]}{.command}={.proven} {end}')" = "PowerCycle=true BootOncePxe=true "
test -z "$(kubectl --context "$context" -n fleet-project-a get machinemanagementsessions -o name)"
test -n "$(kubectl --context "$context" -n fleet-project-a get machine allocation -o jsonpath='{.metadata.deletionTimestamp}')"
for verb in get list watch create delete; do
  test "$(kubectl --context "$context" auth can-i "$verb" machinemanagementsessions --as=system:serviceaccount:fleet-system:fleet-session-customer -n fleet-project-a)" = "yes"
done
for verb in update patch; do
  test "$(kubectl --context "$context" auth can-i "$verb" machinemanagementsessions --as=system:serviceaccount:fleet-system:fleet-session-customer -n fleet-project-a)" = "no"
done
for resource in machines devicemanagementsessions devicecustodies devices; do
  test "$(kubectl --context "$context" auth can-i get "$resource" --as=system:serviceaccount:fleet-system:fleet-session-customer -n fleet-provider)" = "no"
done

run_phase release fleet-smoke-release-run
kubectl --context "$context" get machines -A
if kubectl --context "$context" -n fleet-project-a get machine allocation >/dev/null 2>&1; then
  echo "released project A claim still exists" >&2
  exit 1
fi
test "$(kubectl --context "$context" -n fleet-project-b get machine -o name)" = "machine.metal.datumapis.com/allocation"
test "$(kubectl --context "$context" -n fleet-project-b get machine allocation -o jsonpath='{.status.phase}')" = "Ready"
# The release wiped the Device once, under a fence above both installations,
# and custody now names the reusing consumer's allocation.
kubectl --context "$context" -n fleet-provider get machineallocations,deviceinstallations,devicewipes,devicecustodies
test "$(kubectl --context "$context" -n fleet-provider get devicewipes -o jsonpath='{range .items[*]}{.status.phase}{"\n"}{end}')" = "Succeeded"
test "$(kubectl --context "$context" -n fleet-provider get deviceinstallations -o jsonpath='{range .items[*]}{.status.phase}{"\n"}{end}' | sort -u)" = "Succeeded"
wipe_fence=$(kubectl --context "$context" -n fleet-provider get devicewipes -o jsonpath='{.items[0].status.fence}')
for fence in $(kubectl --context "$context" -n fleet-provider get deviceinstallations -o jsonpath='{.items[*].status.fence}'); do
  test "$fence" -lt "$wipe_fence"
done
released=$(kubectl --context "$context" -n fleet-provider get machineallocations -o jsonpath='{range .items[?(@.status.phase=="Released")]}{.metadata.name}{"\n"}{end}')
reused=$(kubectl --context "$context" -n fleet-provider get machineallocations -o jsonpath='{range .items[?(@.status.phase=="Active")]}{.metadata.name}{"\n"}{end}')
test "$released" = "$winner"
test -n "$reused" && test "$reused" != "$winner"
test "$(kubectl --context "$context" -n fleet-provider get devicecustody synthetic-device-central-01 -o jsonpath='{.spec.holder.type}/{.spec.holder.allocationRef.name}')" = "Allocation/$reused"
