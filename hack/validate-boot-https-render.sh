#!/usr/bin/env bash
# Renders the boot endpoint (config/boot-https) and checks the contract
# docs/operations/https-install.md states: one unprivileged endpoint process
# that is told no digest, and nothing that belongs to an environment.
set -euo pipefail
cd "$(dirname "$0")/.."
kustomize build config/boot-https | python3 -c '
import re
import sys
import yaml
docs = [d for d in yaml.safe_load_all(sys.stdin) if d]
kinds = [(d["kind"], d["metadata"].get("namespace", ""), d["metadata"]["name"]) for d in docs]
assert kinds == [("Deployment", "fleet-boot-https", "fleet-boot-https")], "the render is the endpoint Deployment alone, with no Namespace, Service, NetworkPolicy, Secret or ConfigMap: %s" % kinds
deployment = docs[0]["spec"]
assert deployment["replicas"] == 1 and deployment["strategy"] == {"type": "Recreate"}, "the endpoint keeps its windows in memory: one process, never two at once"
pod = deployment["template"]["spec"]
assert pod["terminationGracePeriodSeconds"] >= 1900, "the endpoint drains its open windows for up to 30 minutes before it stops: %s" % pod.get("terminationGracePeriodSeconds")
assert pod["automountServiceAccountToken"] is False and not pod.get("nodeSelector") and not pod.get("initContainers") and len(pod["containers"]) == 1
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
assert settings == [("FLEET_BOOT_MAX_WINDOWS", "4"), ("FLEET_BOOT_INSTALLER_DIR", "/boot/installer"), ("FLEET_BOOT_BURNIN_DIR", "/boot/burnin"), ("FLEET_BOOT_LOADER_DIGEST", ""), ("FLEET_BOOT_INSTALLER_DIGEST", ""), ("FLEET_BOOT_BURNIN_DIGEST", "")], "the endpoint must find both images, is told no digest, and every setting is stated at its default: %s" % settings
rendered = yaml.safe_dump(docs)
assert not re.search(r"sha256:[0-9a-f]{64}", rendered), "the committed bundle pins no digest: the publish run stamps the image"
assert not re.search(r"\b\d{1,3}(\.\d{1,3}){3}\b", rendered), "the bundle names no address"
restricted = endpoint["securityContext"]
assert restricted["allowPrivilegeEscalation"] is False and restricted["readOnlyRootFilesystem"] is True and restricted["capabilities"] == {"drop": ["ALL"]}, restricted
assert {p["name"]: p["containerPort"] for p in endpoint["ports"]} == {"boot": 8443, "evidence": 9443}, endpoint["ports"]
assert endpoint["readinessProbe"]["exec"]["command"] == ["/usr/local/bin/fleet-boot-https", "probe", "-health-file=/run/health/state"], "the probe opens no connection"
volumes = {v["name"]: {k: w for k, w in v.items() if k != "name"} for v in pod["volumes"]}
mounts = {m["mountPath"]: m["name"] for m in endpoint["volumeMounts"]}
assert mounts == {"/run/boot-tls": "serving", "/run/boot-evidence": "evidence-token", "/run/health": "health"}, mounts
assert volumes["serving"] == {"secret": {"secretName": "fleet-boot-https-serving", "items": [{"key": "tls.crt", "path": "tls.crt"}, {"key": "tls.key", "path": "tls.key"}]}}, volumes["serving"]
assert volumes["evidence-token"] == {"secret": {"secretName": "fleet-boot-https-evidence-token", "items": [{"key": "token", "path": "token"}]}}, volumes["evidence-token"]
assert volumes["health"] == {"emptyDir": {"medium": "Memory", "sizeLimit": "1Mi"}}, volumes["health"]
print("PASS boot endpoint render: one unprivileged endpoint process, told its address and no digest; address, certificate, token and exposure come from the environment")
'

# The window store (config/components/boot-windows) is opt in. Rendered with
# the endpoint, it adds the BootWindow kind, the endpoint's identity, its
# access to the window namespace, and the writer policy, and leaves the
# Deployment as it is.
# Kustomize takes no absolute path, so the overlay is a sibling of the root.
overlay=$(mktemp -d config/.boot-windows-render.XXXXXX)
trap 'rm -rf "$overlay"' EXIT
cat > "$overlay/kustomization.yaml" <<OVERLAY
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources: [../boot-https]
components: [../components/boot-windows]
OVERLAY
kustomize build config/boot-https > "$overlay/endpoint.yaml"
kustomize build "$overlay" | python3 -c '
import sys
import yaml
docs = [d for d in yaml.safe_load_all(sys.stdin) if d]
by = {(d["kind"], d["metadata"].get("namespace", ""), d["metadata"]["name"]): d for d in docs}
namespace, name, username = "fleet-boot-https", "fleet-boot-https", "system:serviceaccount:fleet-boot-https:fleet-boot-https"
windows = "fleet-boot-windows"
assert sorted(by) == sorted([
    ("CustomResourceDefinition", "", "bootwindows.boot.fleet.datumapis.com"),
    ("Deployment", namespace, name),
    ("Role", windows, "fleet-boot-https-windows"),
    ("RoleBinding", windows, "fleet-boot-https-windows"),
    ("ServiceAccount", namespace, name),
    ("ValidatingAdmissionPolicy", "", "fleet-boot-window-writer"),
    ("ValidatingAdmissionPolicyBinding", "", "fleet-boot-window-writer"),
]), "the window store adds the kind, the identity, its access and the writer policy, and nothing else: %s" % sorted(by)
endpoint = list(yaml.safe_load_all(open(sys.argv[1])))
assert [by[("Deployment", namespace, name)]] == [d for d in endpoint if d], "the window store does not change the endpoint Deployment: the endpoint does not use the store yet"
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
assert not [d for d in docs if d["kind"] == "Namespace"], "the environment creates the namespaces"
assert not [d for d in docs if d["kind"] in ("ClusterRole", "ClusterRoleBinding")], "the endpoint holds no cluster-wide access"
policy = by[("ValidatingAdmissionPolicy", "", "fleet-boot-window-writer")]["spec"]
assert policy["failurePolicy"] == "Fail" and policy["matchConstraints"]["resourceRules"] == [{"apiGroups": ["boot.fleet.datumapis.com"], "apiVersions": ["*"], "operations": ["CREATE", "UPDATE"], "resources": ["bootwindows", "bootwindows/status"]}], policy["matchConstraints"]
assert [v["expression"] for v in policy["validations"]] == ["request.userInfo.username == \x27%s\x27" % username, "request.operation != \x27UPDATE\x27 || (has(request.subResource) && request.subResource == \x27status\x27)"], "the policy names the endpoint by username and lets a window change only through its status"
assert by[("ValidatingAdmissionPolicyBinding", "", "fleet-boot-window-writer")]["spec"] == {"policyName": "fleet-boot-window-writer", "validationActions": ["Deny"]}
print("PASS boot window store render: the kind, the endpoint identity, its access to the window namespace alone, and the writer policy; the endpoint Deployment is unchanged")
' "$overlay/endpoint.yaml"
