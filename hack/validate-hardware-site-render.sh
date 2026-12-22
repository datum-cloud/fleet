#!/usr/bin/env bash
# Renders the physical cell's site (config/site/hardware) and checks the
# contract docs/operations/site-execution.md states: one unprivileged site
# process in hardware mode that claims no volume, with the flags the binary
# defines and its configuration and credentials mounted from the objects the
# environment supplies.
set -euo pipefail
cd "$(dirname "$0")/.."
kustomize build config/site/hardware | python3 -c '
import sys
import yaml
docs = [d for d in yaml.safe_load_all(sys.stdin) if d]
kinds = sorted((d["kind"], d["metadata"].get("namespace", ""), d["metadata"]["name"]) for d in docs)
assert kinds == [
    ("Deployment", "fleet-site", "fleet-site"),
    ("Namespace", "", "fleet-site"),
    ("Role", "fleet-coordination", "fleet-site"),
    ("Role", "fleet-site", "fleet-site-leader-election"),
    ("RoleBinding", "fleet-coordination", "fleet-site"),
    ("RoleBinding", "fleet-site", "fleet-site-leader-election"),
    ("ServiceAccount", "fleet-site", "fleet-site"),
], "the render is the site identity and one Deployment, with no ConfigMap, Secret or volume claim: %s" % kinds
deployment = next(d for d in docs if d["kind"] == "Deployment")["spec"]
assert deployment["replicas"] == 1 and deployment["strategy"] == {"type": "Recreate"}, "one site process per cell, never two at once"
assert "volumeClaimTemplates" not in deployment
pod = deployment["template"]["spec"]
assert pod["serviceAccountName"] == "fleet-site" and pod["automountServiceAccountToken"] is False
assert not pod.get("initContainers") and len(pod["containers"]) == 1, "the site is one container"
for field in ("hostNetwork", "hostPID", "hostIPC"):
    assert not pod.get(field), field
context = pod["securityContext"]
assert context["runAsNonRoot"] is True and context["runAsUser"] == context["runAsGroup"] == context["fsGroup"] == 65532, context
assert context["seccompProfile"] == {"type": "RuntimeDefault"}, context
site = pod["containers"][0]
assert site["image"].startswith("ghcr.io/datum-cloud/fleet-site-runtime:"), site["image"]
assert "command" not in site, "the image entrypoint is the site binary"
assert site["args"] == [
    "site",
    "--cell=replace-with-karmada-member",
    "--bmc-credential-dir=/var/run/fleet/bmc",
    "--delivery-methods=/etc/fleet-site-delivery/methods",
    "--dispatch-file=/etc/fleet-site-delivery/dispatch",
    "--metrics-bind-address=:8082",
    "--health-probe-bind-address=:8083",
    "--drain-timeout=30m",
], site["args"]
# The kubelet must not kill a draining site: the grace period covers the
# 30-minute drain and the 150 seconds the site gives cancelled workers.
assert deployment["strategy"] == {"type": "Recreate"} and deployment["replicas"] == 1, "one site process per cell"
assert pod["terminationGracePeriodSeconds"] >= 30 * 60 + 150 + 30, pod["terminationGracePeriodSeconds"]
assert deployment.get("progressDeadlineSeconds", 600) >= pod["terminationGracePeriodSeconds"] + 300, "a rollout that waits out the drain must not be reported failed: %s" % deployment.get("progressDeadlineSeconds")
assert site["env"] == [
    {"name": "FLEET_SITE_PROVIDER", "value": "hardware"},
    {"name": "FLEET_BMC_PROXY", "valueFrom": {"configMapKeyRef": {"name": "fleet-site-bmc-proxy", "key": "url", "optional": True}}},
    {"name": "FLEET_BMC_NETWORKS", "valueFrom": {"configMapKeyRef": {"name": "fleet-site-bmc-networks", "key": "networks", "optional": True}}},
    {"name": "FLEET_BMC_CONTROLLER_RESET", "valueFrom": {"configMapKeyRef": {"name": "fleet-site-bmc-controller-reset", "key": "mode", "optional": True}}},
    {"name": "FLEET_BMC_IPMI_RESET", "valueFrom": {"configMapKeyRef": {"name": "fleet-site-bmc-ipmi-reset", "key": "mode", "optional": True}}},
    {"name": "FLEET_DEVICE_WIPE", "valueFrom": {"configMapKeyRef": {"name": "fleet-site-device-wipe", "key": "mode", "optional": True}}},
    {"name": "FLEET_INTERNET_SSH", "valueFrom": {"configMapKeyRef": {"name": "fleet-site-internet-ssh", "key": "mode", "optional": True}}},
], "the site names no Device and no BMC route but one optional proxy, the BMC networks, two optional BMC reset settings, an optional erase setting and an optional record that SSH was tested, off when absent, for all of them: %s" % site["env"]
restricted = site["securityContext"]
assert not restricted.get("privileged") and restricted["allowPrivilegeEscalation"] is False and restricted["readOnlyRootFilesystem"] is True, restricted
assert restricted["capabilities"] == {"drop": ["ALL"]}, restricted
assert restricted.get("runAsUser", 65532) == 65532, "the container does not override the unprivileged user"
ports = {p["name"]: p["containerPort"] for p in site["ports"]}
assert ports == {"metrics": 8082, "probes": 8083}, ports
for probe, path in (("startupProbe", "/healthz"), ("livenessProbe", "/healthz"), ("readinessProbe", "/readyz")):
    assert site[probe]["httpGet"] == {"path": path, "port": "probes"}, (probe, site[probe])
volumes = {v["name"]: v for v in pod["volumes"]}
assert not [v for v in volumes.values() if "persistentVolumeClaim" in v or "hostPath" in v], "the site claims no volume and mounts no host path"
mounts = {m["mountPath"]: m for m in site["volumeMounts"]}
assert len(mounts) == len(site["volumeMounts"]) == len(volumes), "every volume is mounted once"
assert all(m.get("readOnly") and "subPath" not in m for m in mounts.values()), "every mount is a read-only directory, so the site sees a watched file change"
assert set(mounts) == {"/etc/fleet-site-delivery", "/var/run/fleet/bmc", "/etc/fleet-https-boot", "/var/run/fleet/https-boot", "/var/run/secrets/kubernetes.io/serviceaccount"}, "the site mounts no enrollment and no SSH key: %s" % sorted(mounts)
assert not [a for a in site["args"] if a.startswith(("--config-file", "--ssh-key-file"))], "the removed flags stop the site at startup"
def source(path):
    volume = dict(volumes[mounts[path]["name"]])
    volume.pop("name")
    return volume
assert source("/etc/fleet-site-delivery") == {"configMap": {"name": "fleet-site-delivery"}}, "both delivery keys, in the directory the site watches"
assert source("/var/run/fleet/bmc") == {"secret": {"secretName": "fleet-site-bmc", "defaultMode": 0o400}}
assert site["envFrom"] == [{"configMapRef": {"name": "fleet-site-https-boot", "optional": True}}], "the HTTPS install settings come from one optional ConfigMap: %s" % site["envFrom"]
assert source("/etc/fleet-https-boot") == {"configMap": {"name": "fleet-site-https-boot-root", "optional": True, "items": [{"key": "root.pem", "path": "root.pem"}, {"key": "earlier-roots.pem", "path": "earlier-roots.pem"}]}}, "the boot root comes from its own optional ConfigMap, never the one envFrom imports"
assert source("/var/run/fleet/https-boot") == {"secret": {"secretName": "fleet-site-https-boot-token", "optional": True, "defaultMode": 0o400, "items": [{"key": "token", "path": "token"}]}}
token = source("/var/run/secrets/kubernetes.io/serviceaccount")["projected"]
assert token["defaultMode"] == 0o400 and [next(iter(s)) for s in token["sources"]] == ["serviceAccountToken", "configMap", "downwardAPI"], token
print("PASS hardware site render: %d objects, one unprivileged hardware-mode site process, no volume claim, configuration and credentials from the environment" % len(docs))
'
