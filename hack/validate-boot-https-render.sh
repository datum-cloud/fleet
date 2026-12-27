#!/usr/bin/env bash
# Renders the boot endpoint (config/boot-https) and checks the contract
# docs/operations/https-install.md states: unprivileged endpoint replicas
# that are told no digest, share their windows through the cluster's API,
# are replaced one at a time, and nothing that belongs to an environment.
set -euo pipefail
cd "$(dirname "$0")/.."
kustomize build config/boot-https | python3 -c '
import re
import sys
import yaml
docs = [d for d in yaml.safe_load_all(sys.stdin) if d]
by = {(d["kind"], d["metadata"].get("namespace", ""), d["metadata"]["name"]): d for d in docs}
namespace, name, username = "fleet-boot-https", "fleet-boot-https", "system:serviceaccount:fleet-boot-https:fleet-boot-https"
windows = "fleet-boot-windows"
assert sorted(by) == sorted([
    ("CustomResourceDefinition", "", "bootwindows.boot.fleet.datumapis.com"),
    ("Deployment", namespace, name),
    ("Namespace", "", windows),
    ("PodDisruptionBudget", namespace, name),
    ("Role", windows, "fleet-boot-https-windows"),
    ("RoleBinding", windows, "fleet-boot-https-windows"),
    ("ServiceAccount", namespace, name),
    ("ValidatingAdmissionPolicy", "", "fleet-boot-window-secrets"),
    ("ValidatingAdmissionPolicy", "", "fleet-boot-window-writer"),
    ("ValidatingAdmissionPolicyBinding", "", "fleet-boot-window-secrets"),
    ("ValidatingAdmissionPolicyBinding", "", "fleet-boot-window-writer"),
]), "the render is the endpoint, its disruption budget and its window store, with no Service, NetworkPolicy, Secret or ConfigMap and no namespace but the window store\x27s: %s" % sorted(by)
deployment = by[("Deployment", namespace, name)]["spec"]
labels = {"app.kubernetes.io/name": name}
assert deployment["replicas"] == 2, "two replicas, so one serves while the other is replaced: %s" % deployment["replicas"]
assert deployment["strategy"] == {"type": "RollingUpdate", "rollingUpdate": {"maxUnavailable": 0, "maxSurge": 1}}, "a new replica is ready before an old one stops: %s" % deployment["strategy"]
assert deployment["minReadySeconds"] >= 5, "a new replica takes traffic before the next old one goes"
assert deployment["selector"] == {"matchLabels": labels} and deployment["template"]["metadata"]["labels"] == labels
pod = deployment["template"]["spec"]
seconds = lambda text: sum(int(n) * {"h": 3600, "m": 60, "s": 1}[unit] for n, unit in re.findall(r"(\d+)([hms])", text))
variables = {e["name"]: e.get("value", "") for e in pod["containers"][0]["env"]}
delay, finish = seconds(variables["FLEET_BOOT_SHUTDOWN_DELAY"]), seconds(variables["FLEET_BOOT_SHUTDOWN_TIMEOUT"])
assert delay >= 75, "a stopping endpoint keeps serving for longer than a load balancer that sends to Pods directly keeps sending to it, about a minute: %s" % delay
assert finish >= 120, "the requests in flight then get the time of a kernel or initrd download on a slow link: %s" % finish
assert delay + finish + 15 <= pod["terminationGracePeriodSeconds"] <= delay + finish + 60, "the grace period covers the delay, the requests in flight and a margin, and no window is waited for: %s" % pod.get("terminationGracePeriodSeconds")
assert pod["serviceAccountName"] == name and pod["automountServiceAccountToken"] is True, "the endpoint reaches its windows with its ServiceAccount token"
assert not pod.get("nodeSelector") and not pod.get("initContainers") and len(pod["containers"]) == 1
assert pod["topologySpreadConstraints"] == [{"maxSkew": 1, "topologyKey": "kubernetes.io/hostname", "whenUnsatisfiable": "ScheduleAnyway", "labelSelector": {"matchLabels": labels}}], "the replicas prefer different nodes and still schedule on one: %s" % pod.get("topologySpreadConstraints")
assert not pod.get("affinity"), "spreading is a preference, stated once"
for field in ("hostNetwork", "hostPID", "hostIPC"):
    assert not pod.get(field), field
context = pod["securityContext"]
assert context["runAsNonRoot"] is True and context["runAsUser"] == context["runAsGroup"] == 65532 and context["seccompProfile"] == {"type": "RuntimeDefault"}, context
endpoint = pod["containers"][0]
assert endpoint["image"].startswith("ghcr.io/datum-cloud/fleet-boot-https:"), endpoint["image"]
assert "command" not in endpoint, "the image entrypoint is the endpoint binary"
assert "args" not in endpoint, "every setting is a variable an environment patches by name, so the endpoint takes no argument: %s" % endpoint.get("args")
assert endpoint["env"][0] == {"name": "FLEET_BOOT_ADDRESS", "valueFrom": {"configMapKeyRef": {"name": "fleet-boot-https", "key": "boot-address"}}}, endpoint["env"][0]
settings = [(e["name"], e.get("value", "")) for e in endpoint["env"][1:]]
assert settings == [("FLEET_BOOT_MAX_WINDOWS", "4"), ("FLEET_BOOT_INSTALLER_DIR", "/boot/installer"), ("FLEET_BOOT_BURNIN_DIR", "/boot/burnin"), ("FLEET_BOOT_PREVIOUS_DIR", "/boot/previous"), ("FLEET_BOOT_LOADER_DIGEST", ""), ("FLEET_BOOT_INSTALLER_DIGEST", ""), ("FLEET_BOOT_BURNIN_DIGEST", ""),
    ("FLEET_BOOT_WINDOWS_NAMESPACE", windows), ("FLEET_BOOT_IMAGE_BUCKETS", ""), ("FLEET_BOOT_FRESH_READS_PER_SECOND", "10"), ("FLEET_BOOT_FRESH_READS_BURST", "20"), ("FLEET_BOOT_PROBE_READS_PER_SECOND", "2"), ("FLEET_BOOT_PROBE_READS_BURST", "4"),
    ("FLEET_BOOT_WORKER_READS_PER_SECOND", "10"), ("FLEET_BOOT_WORKER_READS_BURST", "20"), ("FLEET_BOOT_API_TIMEOUT", "3s"), ("FLEET_BOOT_LOAD_TIMEOUT", "2m0s"), ("FLEET_BOOT_SHUTDOWN_DELAY", "1m15s"), ("FLEET_BOOT_SHUTDOWN_TIMEOUT", "2m0s")], "the endpoint must find both images, is told no digest, keeps its windows where its Role is, and every setting is stated at its default: %s" % settings
rendered = yaml.safe_dump(by[("Deployment", namespace, name)])
assert not re.search(r"sha256:[0-9a-f]{64}", rendered), "the committed bundle pins no digest: the publish run stamps the image"
assert not re.search(r"\b\d{1,3}(\.\d{1,3}){3}\b", yaml.safe_dump([d for d in docs if d["kind"] != "CustomResourceDefinition"])), "the bundle names no address"
restricted = endpoint["securityContext"]
assert restricted["allowPrivilegeEscalation"] is False and restricted["readOnlyRootFilesystem"] is True and restricted["capabilities"] == {"drop": ["ALL"]}, restricted
assert {p["name"]: p["containerPort"] for p in endpoint["ports"]} == {"boot": 8443, "evidence": 9443}, endpoint["ports"]
assert endpoint["readinessProbe"]["exec"]["command"] == ["/usr/local/bin/fleet-boot-https", "probe", "-health-file=/run/health/state"], "the readiness probe opens no connection, and is true only once the windows are loaded"
assert endpoint["livenessProbe"]["exec"]["command"] == ["/usr/local/bin/fleet-boot-https", "probe", "-live", "-health-file=/run/health/state"], "the liveness probe reads the same file and does not depend on the API server"
assert endpoint["livenessProbe"]["periodSeconds"] * endpoint["livenessProbe"]["failureThreshold"] == 30, "the liveness probe gives a running replica 30 seconds: %s" % endpoint["livenessProbe"]
startup = endpoint.get("startupProbe") or {}
assert startup.get("exec", {}).get("command") == endpoint["livenessProbe"]["exec"]["command"], "the startup probe waits for the first write of the health file, as the liveness probe checks it, and not for the API server: %s" % startup
assert startup["periodSeconds"] <= 5 and startup["periodSeconds"] * startup["failureThreshold"] >= 300 and "initialDelaySeconds" not in endpoint["livenessProbe"], "a replica reading about 590 MB of boot files from a cold disk gets five minutes before the liveness probe counts, and a fast start is not held back: %s" % startup
assert "preStop" not in yaml.safe_dump(endpoint), "the endpoint delays its own shutdown"
volumes = {v["name"]: {k: w for k, w in v.items() if k != "name"} for v in pod["volumes"]}
mounts = {m["mountPath"]: m["name"] for m in endpoint["volumeMounts"]}
assert mounts == {"/run/boot-tls": "serving", "/run/boot-evidence": "evidence-token", "/run/health": "health"}, mounts
assert volumes["serving"] == {"secret": {"secretName": "fleet-boot-https-serving", "items": [{"key": "tls.crt", "path": "tls.crt"}, {"key": "tls.key", "path": "tls.key"}]}}, volumes["serving"]
assert volumes["evidence-token"] == {"secret": {"secretName": "fleet-boot-https-evidence-token"}}, "no key is required, so the shared token and the sites\x27 own may each be absent: %s" % volumes["evidence-token"]
assert volumes["health"] == {"emptyDir": {"medium": "Memory", "sizeLimit": "1Mi"}}, volumes["health"]
budget = by[("PodDisruptionBudget", namespace, name)]["spec"]
assert budget == {"minAvailable": 1, "selector": {"matchLabels": labels}}, "a voluntary disruption leaves one replica serving: %s" % budget
print("PASS boot endpoint render: two unprivileged replicas replaced one at a time, told their address and no digest; address, certificate, token and exposure come from the environment")

crd = by[("CustomResourceDefinition", "", "bootwindows.boot.fleet.datumapis.com")]["spec"]
assert crd["scope"] == "Namespaced" and crd["names"]["kind"] == "BootWindow" and [v["name"] for v in crd["versions"]] == ["v1alpha1"], crd["names"]
version = crd["versions"][0]
assert version["subresources"] == {"status": {}}, "status is a subresource"
spec = version["schema"]["openAPIV3Schema"]["properties"]["spec"]
assert {"rule": "self == oldSelf", "message": "a window\x27s spec never changes"} in spec["x-kubernetes-validations"], "spec is immutable"
assert not [p for p in spec["properties"] if "uid" in p.lower()], "no spec field holds an object UID"
assert windows != namespace, "the windows and their Secrets live apart from the endpoint\x27s serving certificate and tokens"
rules = by[("Role", windows, "fleet-boot-https-windows")]["rules"]
assert rules == [
    {"apiGroups": ["boot.fleet.datumapis.com"], "resources": ["bootwindows"], "verbs": ["get", "list", "watch", "create", "delete"]},
    {"apiGroups": ["boot.fleet.datumapis.com"], "resources": ["bootwindows/status"], "verbs": ["update"]},
    {"apiGroups": [""], "resources": ["secrets"], "verbs": ["get", "list", "watch", "create", "update", "delete"]},
], "the endpoint reaches its windows, their status and their Secrets, in the window namespace only: %s" % rules
assert [(d["kind"], d["metadata"].get("namespace", "")) for d in docs if d["kind"] in ("Role", "RoleBinding")] == [("Role", windows), ("RoleBinding", windows)], "the endpoint holds no access in its own namespace, so it reaches no Secret there"
binding = by[("RoleBinding", windows, "fleet-boot-https-windows")]
assert binding["roleRef"] == {"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "fleet-boot-https-windows"}, binding["roleRef"]
assert binding["subjects"] == [{"kind": "ServiceAccount", "name": name, "namespace": namespace}], binding["subjects"]
assert [d["metadata"]["name"] for d in docs if d["kind"] == "Namespace"] == [windows], "the bundle creates the window namespace and the environment creates the endpoint\x27s"
assert not [d for d in docs if d["kind"] in ("ClusterRole", "ClusterRoleBinding")], "the endpoint holds no cluster-wide access"
policy = by[("ValidatingAdmissionPolicy", "", "fleet-boot-window-writer")]["spec"]
assert policy["failurePolicy"] == "Fail" and policy["matchConstraints"]["resourceRules"] == [{"apiGroups": ["boot.fleet.datumapis.com"], "apiVersions": ["*"], "operations": ["CREATE", "UPDATE"], "resources": ["bootwindows", "bootwindows/status"]}], policy["matchConstraints"]
assert [v["expression"] for v in policy["validations"]] == ["request.userInfo.username == \x27%s\x27" % username, "request.operation != \x27UPDATE\x27 || (has(request.subResource) && request.subResource == \x27status\x27)"], "the policy names the endpoint by username and lets a window change only through its status"
assert username == "system:serviceaccount:%s:%s" % (namespace, pod["serviceAccountName"]), "the policy names the ServiceAccount the endpoint runs as"
assert by[("ValidatingAdmissionPolicyBinding", "", "fleet-boot-window-writer")]["spec"] == {"policyName": "fleet-boot-window-writer", "validationActions": ["Deny"]}
guard = by[("ValidatingAdmissionPolicy", "", "fleet-boot-window-secrets")]["spec"]
store = by[("Namespace", "", windows)]["metadata"].get("labels", {})
selector = guard["matchConstraints"]["namespaceSelector"]
assert list(selector) == ["matchLabels"] and selector["matchLabels"] and all(store.get(k) == v for k, v in selector["matchLabels"].items()), "the Secret policy selects the window namespace by a label that namespace carries: %s %s" % (selector, store)
assert guard["failurePolicy"] == "Fail" and guard["matchConstraints"]["resourceRules"] == [{"apiGroups": [""], "apiVersions": ["*"], "operations": ["CREATE", "UPDATE"], "resources": ["secrets"]}], guard["matchConstraints"]
assert guard["validations"][0]["expression"] == "request.userInfo.username == \x27%s\x27" % username, "the Secret policy names the identity the endpoint runs as"
assert len(guard["validations"]) == 2 and "boot-window-" in guard["validations"][1]["expression"] and "BootWindow" in guard["validations"][1]["expression"], "the Secret policy admits only a window\x27s Secret, owned by its window"
assert by[("ValidatingAdmissionPolicyBinding", "", "fleet-boot-window-secrets")]["spec"] == {"policyName": "fleet-boot-window-secrets", "validationActions": ["Deny"]}
print("PASS boot window store render: the kind, the window namespace, the endpoint identity, its access to that namespace alone, the writer policy that names the identity the endpoint runs as, and the policy that keeps every other Secret out of the window namespace")
'
