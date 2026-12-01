#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."
render=$(mktemp)
trap 'rm -f "$render"' EXIT
kustomize build config/site/dhcp/producer > "$render"
python3 - "$render" <<'PY'
import pathlib, sys, yaml

docs = list(yaml.safe_load_all(pathlib.Path(sys.argv[1]).read_text()))
assert all(doc['kind'] not in ('Secret', 'ConfigMap', 'PersistentVolumeClaim') for doc in docs)
deployments = [doc for doc in docs if doc['kind'] == 'Deployment']
assert len(deployments) == 1
deployment = deployments[0]
assert deployment['metadata']['name'] == 'fleet-site-boot'
assert deployment['spec']['replicas'] == 1
assert deployment['spec']['strategy']['type'] == 'Recreate'
pod = deployment['spec']['template']['spec']
assert pod['automountServiceAccountToken'] is False
assert not pod.get('hostNetwork')
assert pod['securityContext']['runAsUser'] == 65532
assert pod['securityContext']['runAsNonRoot'] is True
assert pod['securityContext']['fsGroup'] == 65532
containers = {container['name']: container for container in pod['containers']}
assert set(containers) == {'boot', 'dhcp-feed'}
assert containers['boot']['command'] == ['fleet-multiplane', 'boot-service']
assert containers['dhcp-feed']['command'][:2] == ['fleet-multiplane', 'dhcp-feed']
volumes = {volume['name']: volume for volume in pod['volumes']}
assert volumes['state']['persistentVolumeClaim']['claimName'] == 'fleet-site-state'
for name in ('dhcp-sync-token', 'dhcp-feed-tls'):
    assert volumes[name]['secret']['defaultMode'] == 0o440
for container in containers.values():
    assert container['image'] == '${FLEET_SITE_IMAGE}'
    security = container['securityContext']
    assert security['allowPrivilegeEscalation'] is False
    assert security['readOnlyRootFilesystem'] is True
    assert security['capabilities'] == {'drop': ['ALL']}
    assert not security.get('privileged')
    assert not any(port.get('hostPort') for port in container.get('ports', []))
    mounts = {mount['mountPath']: mount for mount in container['volumeMounts']}
    assert mounts['/var/lib/fleet-local'] == {'name': 'state', 'mountPath': '/var/lib/fleet-local', 'subPath': 'journal', 'readOnly': True}
    assert mounts['/var/lib/fleet-boot']['subPath'] == 'boot-evidence'
    assert not mounts['/var/lib/fleet-boot'].get('readOnly')
    assert all('libvirt' not in mount for mount in mounts)
    assert {'name': 'FLEET_SITE_PROVIDER', 'value': 'redfish'} in container['env']
feed = containers['dhcp-feed']
assert feed['securityContext']['runAsUser'] == 65532
assert feed['securityContext']['runAsNonRoot'] is True
assert '-tls-cert' in feed['command'] and '-tls-key' in feed['command']
assert '-sync-token-file' in feed['command'] and '-delivery-methods' in feed['command']
enrollment = next(env for env in feed['env'] if env['name'] == 'FLEET_REDFISH_ENROLLMENT')
assert enrollment['valueFrom']['configMapKeyRef'] == {'name': 'fleet-site-redfish-enrollment', 'key': 'enrollment'}
assert not any('hostPath' in volume for volume in volumes.values())
for service in [doc for doc in docs if doc['kind'] == 'Service']:
    assert service['spec'].get('type', 'ClusterIP') == 'ClusterIP'
    assert not service['spec'].get('externalIPs')
print('PASS inactive producer: real roles, shared journal/evidence, external enrollment and secrets, no hypervisor or public endpoint')
PY
