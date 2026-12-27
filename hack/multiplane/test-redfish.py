#!/usr/bin/env python3
"""Offline checks for the Redfish acceptance mode (run.sh --redfish).

Renders the Redfish site overlays and a staged Redfish source revision with
the real kustomize, and checks the static contracts the live run relies on:
the site process has no hypervisor path, only the runtime is privileged, the lab
enrollment matches the lab targets, and every phase is implemented. Never
contacts a container runtime or cluster.
"""
import argparse
import importlib
import json
import os
import pathlib
import re
import shutil
import subprocess
import sys
import tempfile

root = pathlib.Path(sys.argv[1]).resolve()
os.environ['FLEET_SITE_PROVIDER'] = 'redfish'
sys.path.insert(0, str(root / 'hack/multiplane'))
import flux  # noqa: E402  (reads FLEET_SITE_PROVIDER at import)


def documents(text):
    """Rendered YAML as objects: PyYAML when present, otherwise yq (both are on CI runners)."""
    try:
        import yaml
        return [d for d in yaml.safe_load_all(text) if d]
    except ImportError:
        out = subprocess.run(['yq', '-o=json', '-I=0', '.'], input=text, text=True, capture_output=True, check=True).stdout
        return [json.loads(line) for line in out.splitlines() if line.strip() not in ('', 'null')]

failures = []


def check(name, ok, detail=''):
    if not ok:
        failures.append(name + (': ' + detail if detail else ''))


def build(path):
    r = subprocess.run(['kustomize', 'build', str(path)], text=True, capture_output=True)
    if r.returncode:
        failures.append('render %s: %s' % (path, r.stderr[-300:]))
        return []
    return documents(r.stdout)


services = build(root / 'config/site/redfish/services')
deployments = {d['metadata']['name']: d for d in services if d.get('kind') == 'Deployment'}
check('the Redfish site is one Deployment', sorted(deployments) == ['fleet-site'], str(sorted(deployments)))


def containers(rendered):
    site = next((d for d in rendered if d.get('kind') == 'Deployment' and d['metadata']['name'] == 'fleet-site'), {})
    return {c['name']: c for c in site.get('spec', {}).get('template', {}).get('spec', {}).get('containers', [])}


def volumes(rendered):
    site = next((d for d in rendered if d.get('kind') == 'Deployment' and d['metadata']['name'] == 'fleet-site'), {})
    return {v['name']: next(k for k in v if k != 'name') for v in site.get('spec', {}).get('template', {}).get('spec', {}).get('volumes', [])}


def site_enrollment(rendered, container):
    """The enrollment a site container reads, through its ConfigMap reference."""
    ref = next((e.get('valueFrom', {}).get('configMapKeyRef', {}) for e in container.get('env', []) if e['name'] == 'FLEET_REDFISH_ENROLLMENT'), {})
    return json.loads(next((d['data'].get(ref.get('key'), '{}') for d in rendered if d.get('kind') == 'ConfigMap' and d['metadata']['name'] == ref.get('name')), '{}'))


pod = containers(services)
check('the Redfish site Pod holds the site process, the runtime, the lab BMC and the report relay', sorted(pod) == ['bmc', 'libvirt', 'report-relay', 'site'], str(sorted(pod)))
container = pod.get('site', {})
env = {e['name']: e.get('value') for e in container.get('env', [])}
mounts = container.get('volumeMounts', [])
check('the Redfish site process selects the Redfish provider', env.get('FLEET_SITE_PROVIDER') == 'redfish' and 'FLEET_LIBVIRT_URI' not in env, str(env.keys()))
check('the Redfish site process has no libvirt socket or lab disk mount', not any('libvirt' in m['name'] + m['mountPath'] or 'lab-disks' in m['name'] for m in mounts), str(mounts))
check('the Redfish site process reads the console capture read-only', any(m['name'] == 'lab-console' and m.get('readOnly') for m in mounts))
check('the Redfish site process mounts no BMC credential', not any(m['name'] in ('credentials', 'tls') for m in mounts), str(mounts))
check('the Redfish site process reads per-Device credentials from the credential namespace', env.get('FLEET_SITE_CREDENTIALS_NAMESPACE') == 'fleet-site-credentials'
      and env.get('FLEET_SITE_WORKER_IDENTITY_NAMESPACE') == 'fleet-site-worker-identity')
kinds = volumes(services)
check('the Redfish site Pod claims no volume', kinds and set(kinds.values()) <= {'emptyDir', 'configMap', 'secret', 'projected'}, str(kinds))
check('lab disks, consoles, media and BMC state last as long as the Pod', all(kinds.get(v) == 'emptyDir' for v in ('lab-disks', 'lab-console', 'lab-media', 'bmc-state', 'boot-evidence')), str(kinds))
enrollment = site_enrollment(services, container)
targets = json.loads((root / 'hack/redfish-lab/targets.json').read_text())
by_system = {t['system']: t for t in targets}
check('every enrolled BMC endpoint is the fixed BMC Service', enrollment.get('targets') and all(t.get('endpoint') == 'https://%s:8443' % flux.BMC_SERVICE_IP for t in enrollment['targets']))
check('lab DHCP is static and the enrollment names no boot NIC or address', enrollment.get('dhcp') == 'static' and not any('provisioning' in t or 'mac' in t for t in enrollment.get('targets', [])))
check('a static enrollment names no DHCP instances', 'dhcpInstances' not in enrollment, str(enrollment.get('dhcpInstances')))
check('enrollment matches the lab targets exactly', len(enrollment.get('targets', [])) == 2 and all(
    t['systemID'] in by_system and by_system[t['systemID']]['uuid'] == t['systemUUID']
    and by_system[t['systemID']]['console'].endswith('/' + t['console']) for t in enrollment.get('targets', [])), json.dumps(enrollment)[:300])
check('only target A is the published capacity Device', [t.get('device') for t in enrollment.get('targets', [])][:1] == ['fleet-provider/synthetic-device-central-01']
      and enrollment['targets'][0].get('systemID') == 'System-1')

privileged = [n for n, c in pod.items() if c.get('securityContext', {}).get('privileged')]
check('only the runtime is privileged in Redfish mode', privileged == ['libvirt'], str(privileged))
socket_holders = sorted(n for n, c in pod.items() if any(m['name'] == 'libvirt-socket' for m in c.get('volumeMounts', [])))
check('only the runtime and the lab BMC hold the libvirt socket', socket_holders == ['bmc', 'libvirt'], str(socket_holders))
check('BMC image and Service IP substituted by Flux', pod.get('bmc', {}).get('image') == '${FLEET_BMC_IMAGE}' and any(
    d.get('kind') == 'Service' and d['metadata']['name'] == 'fleet-site-bmc' and d['spec']['clusterIP'] == '${FLEET_BMC_SERVICE_IP}'
    and d['spec']['selector'] == {'app.kubernetes.io/name': 'fleet-site'} for d in services))
check('the site process and the runtime select the Redfish provider', all(any(e.get('name') == 'FLEET_SITE_PROVIDER' and e.get('value') == 'redfish' for e in pod.get(n, {}).get('env', []))
                                                                          for n in ('site', 'libvirt')))
check('only the site process holds the API token', [n for n, c in pod.items() if any(m['name'] == 'api-token' for m in c.get('volumeMounts', []))] == ['site'])

check('static Redfish services run no DHCP of their own', not any(n in ('kea', 'dhcp-sync') for n in pod) and not any('--sync-token-file' in a for a in container.get('command', [])))

# Synchronized lab DHCP (run.sh --synced-dhcp).
synced_services = build(root / 'config/site/redfish/synced/services')
runtime_containers = containers(synced_services)
synced_env = {e['name']: e.get('value') for e in runtime_containers.get('site', {}).get('env', [])}
synced_enrollment = site_enrollment(synced_services, runtime_containers.get('site', {}))
check('the synced site changes only the DHCP mode and declares the one lab instance', synced_enrollment.get('dhcp') == 'synced' and synced_enrollment.get('dhcpInstances') == ['lab-kea']
      and {k: v for k, v in dict(synced_enrollment, dhcp='static').items() if k != 'dhcpInstances'} == enrollment and synced_env == env)
check('the synced site Pod adds Kea and the synchronizer', sorted(runtime_containers) == ['bmc', 'dhcp-sync', 'kea', 'libvirt', 'report-relay', 'site'], str(sorted(runtime_containers)))
check('Kea and the synchronizer are not privileged and add only the network capabilities Kea needs',
      not any(runtime_containers.get(n, {}).get('securityContext', {}).get('privileged') for n in ('kea', 'dhcp-sync'))
      and runtime_containers.get('kea', {}).get('securityContext', {}).get('capabilities') == {'drop': ['ALL'], 'add': ['NET_BIND_SERVICE', 'NET_RAW']}
      and runtime_containers.get('dhcp-sync', {}).get('securityContext', {}).get('capabilities') == {'drop': ['ALL']})
sync_args = runtime_containers.get('dhcp-sync', {}).get('command', [])
check('the synchronizer reports as one fixed instance over TLS', '-instance=lab-kea' in sync_args and '-feed=https://fleet-site-dhcp-feed.fleet-site.svc:8081' in sync_args
      and '-ca-file=/etc/fleet-dhcp-tls/ca.crt' in sync_args, str(sync_args))
check('Kea makes its control socket directory 0750 and waits for the lab bridge', 'chmod 0750 /var/run/kea' in ' '.join(runtime_containers.get('kea', {}).get('command', []))
      and 'fleetpxe0' in ' '.join(runtime_containers.get('kea', {}).get('command', [])))
site_command = runtime_containers.get('site', {}).get('command', [])
check('the site process serves the feed over TLS', site_command[:2] == ['fleet-multiplane', 'site'] and all(any(a.startswith(f) for a in site_command) for f in ('--sync-token-file=', '--tls-cert=', '--tls-key=')), str(site_command))
check('the feed Service selects the site Pod', any(d.get('kind') == 'Service' and d['metadata']['name'] == 'fleet-site-dhcp-feed' and d['spec']['selector'] == {'app.kubernetes.io/name': 'fleet-site'} for d in synced_services))
feed_enrollment = synced_enrollment
check('the expected DHCP instance set is the one synchronizer\'s instance', ['-instance=' + i for i in feed_enrollment.get('dhcpInstances', [])] == [a for a in sync_args if a.startswith('-instance=')], str(feed_enrollment.get('dhcpInstances')))
check('the lab BMC defines the network without DHCP', any(e == {'name': 'FLEET_LAB_DHCP', 'value': 'synced'} for e in runtime_containers.get('bmc', {}).get('env', [])))
kea_config = json.loads(next((d['data']['kea-dhcp4.conf'] for d in synced_services if d.get('kind') == 'ConfigMap' and d['metadata']['name'] == 'fleet-site-dhcp-base'), '{}'))
subnets = kea_config.get('Dhcp4', {}).get('subnet4', [])
check('lab Kea serves the bridge subnet from reservations only, with the boot program', kea_config.get('Dhcp4', {}).get('interfaces-config', {}).get('interfaces') == ['fleetpxe0']
      and len(subnets) == 1 and subnets[0].get('subnet') == '192.168.77.0/24' and 'pools' not in subnets[0]
      and subnets[0].get('user-context') == {'fleet-reservation-ranges': ['192.168.77.100-192.168.77.199']}
      and subnets[0].get('boot-file-name') == 'http://${FLEET_BOOT_SERVICE_IP}:8080/pxe/boot.ipxe'
      and kea_config['Dhcp4'].get('control-socket', {}).get('socket-name') == '/var/run/kea/kea4-ctrl-socket', json.dumps(kea_config)[:300])
check('no Secret in the synced services', not any(d.get('kind') == 'Secret' for d in synced_services))
synced_kinds = volumes(synced_services)
missing = {m['name'] for c in runtime_containers.values() for m in c.get('volumeMounts', [])} - set(synced_kinds)
check('the synced site Pod mounts only volumes it declares', not missing, str(missing))
check('the synced site Pod claims no volume, and Kea keeps its leases in the Pod', set(synced_kinds.values()) <= {'emptyDir', 'configMap', 'secret', 'projected'}
      and synced_kinds.get('kea-leases') == 'emptyDir' and synced_kinds.get('kea-control') == 'emptyDir', str(synced_kinds))
os.environ['FLEET_LAB_DHCP'] = 'synced'
importlib.reload(flux)
check('synced Flux inventory holds the base configuration, the feed enrollment and the feed Service',
      {'fleet-site_fleet-site-dhcp-base__ConfigMap', 'fleet-site_fleet-site-dhcp-feed__Service', 'fleet-site_fleet-site-redfish-enrollment__ConfigMap'} <= set(flux.LAYER_INVENTORY['flux-system/fleet-site-services']))
# Synced mode runs real IPAM on the platform cluster: its namespace,
# PostgreSQL and NetworkPolicy from this source, exactly, and its apiserver
# from IPAM's published manifests pinned by digest.
check('synced platform waits for both IPAM layers', flux.EXPECTED['platform'][-2:] == ['flux-system/ipam-system', 'flux-system/ipam-apiserver'])
ipam_layer = build(root / 'config/multiplane/ipam')
ipam_ids = sorted('%s_%s_%s_%s' % (d['metadata'].get('namespace', ''), d['metadata']['name'], d['apiVersion'].rpartition('/')[0], d['kind']) for d in ipam_layer)
check('IPAM layer inventory is exact', ipam_ids == flux.PLATFORM_LAYER_INVENTORY['flux-system/ipam-system'], str(ipam_ids))
# Flux writes each colon in an inventory name as two underscores, so no
# expected inventory ID may hold one.
colons = [i for ids in list(flux.PLATFORM_LAYER_INVENTORY.values()) + list(flux.LAYER_INVENTORY.values()) for i in ids if ':' in i]
check('expected inventory IDs use Flux\'s escaping', not colons, str(colons))
check('no Secret in the IPAM layer', not any(d.get('kind') == 'Secret' for d in ipam_layer))
postgres = next((d for d in ipam_layer if d.get('kind') == 'StatefulSet'), {}).get('spec', {}).get('template', {}).get('spec', {})
check('IPAM PostgreSQL is pinned and reads its password from the enrolled Secret',
      re.search(r'@sha256:[0-9a-f]{64}$', postgres.get('containers', [{}])[0].get('image', '')) is not None
      and {'name': 'POSTGRES_PASSWORD', 'valueFrom': {'secretKeyRef': {'name': 'postgres-credentials', 'key': 'password'}}} in postgres['containers'][0].get('env', []))
ipam_flux = documents((root / 'config/multiplane/clusters/platform-ipam/ipam.yaml').read_text())
ipam_source = next((d for d in ipam_flux if d['kind'] == 'OCIRepository'), {})
ipam_apiserver = next((d for d in ipam_flux if d['kind'] == 'Kustomization' and d['metadata']['name'] == 'ipam-apiserver'), {}).get('spec', {})
check('IPAM manifests and image pinned by digest', ipam_source.get('spec', {}).get('ref') == {'digest': flux.IPAM_KUSTOMIZE_DIGEST}
      and ipam_source['spec']['url'] == 'oci://ghcr.io/milo-os/ipam-kustomize' and ipam_apiserver.get('path') == './base'
      and [i['name'] + '@' + i['digest'] for i in ipam_apiserver.get('images', [])] == [flux.IPAM_IMAGE])
check('IPAM delegates to the provider Milo API with quota off', ipam_apiserver.get('targetNamespace') == 'ipam-system'
      and {'name': 'milo-provider', 'namespace': 'flux-system'} in ipam_apiserver.get('dependsOn', [])
      and all(x in json.dumps(ipam_apiserver['patches']) for x in ('{name: ENABLE_QUOTA, value: \\"false\\"}', 'AUTHORIZATION_KUBECONFIG', 'ipam-milo-credentials', 'ipam-apiserver-tls')))
os.environ['FLEET_LAB_DHCP'] = 'static'
importlib.reload(flux)
check('static mode runs no IPAM', 'flux-system/ipam-apiserver' not in flux.EXPECTED['platform'] and not flux.PLATFORM_LAYER_INVENTORY)
provider_milo = json.dumps(build(root / 'config/multiplane/milo/provider'))
check('provider Milo API runs the aggregation layer', all(f in provider_milo for f in (
    '--proxy-client-cert-file=/private/front-proxy-client.crt', '--requestheader-client-ca-file=/private/front-proxy-ca.crt',
    '--requestheader-allowed-names=fleet-front-proxy-client', '--requestheader-extra-headers-prefix=X-Remote-Extra-')))
milo_py = (root / 'hack/multiplane/milo.py').read_text()
check('the lab claims from IPAM, not a stand-in CRD', 'ipclaims.yaml' not in milo_py and not (root / 'internal/multiplane/ipam.go').exists()
      and "'reservations':{'leading':100,'trailing':56,'unitPrefixLength':32}" in milo_py and "'cidr':'192.168.77.0/24'" in milo_py)

# IPAM evidence: a claim's record must come from inside the boot window, and
# name an allocation that names the claim back and holds exactly address/32.
import redfish_steps  # noqa: E402
state = lambda frm, to, claims, allocations: {'from': frm, 'to': to, 'sample': {'claims': claims, 'allocations': allocations}}
claim = {'name': 'op-a-boot', 'phase': 'Bound', 'address': '192.168.77.100', 'allocation': 'alloc-1'}
allocation = {'name': 'alloc-1', 'claim': 'op-a-boot', 'cidr': '192.168.77.100/32', 'phase': 'Ready'}
t0 = redfish_steps.at('2026-11-20T10:00:00Z').timestamp()
held = [state('2026-11-20T10:00:00Z', '2026-11-20T10:05:00Z', [claim], [allocation])]
check('IPAM record found inside the window', (redfish_steps.ipam_record(held, 'op-a-boot', '192.168.77.100', t0 + 60, t0 + 120) or {}).get('allocation') == 'alloc-1')
check('IPAM record outside the window refused', redfish_steps.ipam_record(held, 'op-a-boot', '192.168.77.100', t0 + 400, t0 + 500) is None)
check('IPAM record for another address refused', redfish_steps.ipam_record(held, 'op-a-boot', '192.168.77.101', t0, t0 + 60) is None)
check('IPAM record for another claim refused', redfish_steps.ipam_record(held, 'op-b-boot', '192.168.77.100', t0, t0 + 60) is None)
for name, bad in (('names another claim', dict(allocation, claim='op-b-boot')), ('holds a wider block', dict(allocation, cidr='192.168.77.100/31'))):
    check('IPAM allocation that %s refused' % name, redfish_steps.ipam_record([state('2026-11-20T10:00:00Z', '2026-11-20T10:05:00Z', [claim], [bad])],
                                                                         'op-a-boot', '192.168.77.100', t0, t0 + 60) is None)
check('a pending claim is not an allocation', redfish_steps.ipam_record([state('2026-11-20T10:00:00Z', '2026-11-20T10:05:00Z', [dict(claim, phase='Pending')], [allocation])],
                                                                        'op-a-boot', '192.168.77.100', t0, t0 + 60) is None)
check('a failed sample is no record', redfish_steps.ipam_record([{'from': '2026-11-20T10:00:00Z', 'to': '2026-11-20T10:05:00Z', 'sample': {'error': 'timed out'}}],
                                                                'op-a-boot', '192.168.77.100', t0, t0 + 60) is None)
failed = lambda frm, to: {'from': frm, 'to': to, 'sample': {'error': 'connection refused'}}
outage = [state('2026-11-20T09:55:00Z', '2026-11-20T09:59:58Z', [claim], [allocation]), failed('2026-11-20T10:00:00Z', '2026-11-20T10:01:00Z')]
check('an IPAM outage inside the window, bracketed by the same allocation, is a record',
      (redfish_steps.ipam_record(outage + [state('2026-11-20T10:01:02Z', '2026-11-20T10:05:00Z', [claim], [allocation])], 'op-a-boot', '192.168.77.100', t0 + 10, t0 + 50) or {}).get('observedTo') == '2026-11-20T10:05:00Z')
check('an outage bracketed by another allocation is no record',
      redfish_steps.ipam_record(outage + [state('2026-11-20T10:01:02Z', '2026-11-20T10:05:00Z', [dict(claim, allocation='alloc-2')], [dict(allocation, name='alloc-2')])],
                                'op-a-boot', '192.168.77.100', t0 + 10, t0 + 50) is None)
check('an answer inside the window without the allocation breaks the bracket',
      redfish_steps.ipam_record([outage[0], state('2026-11-20T10:00:00Z', '2026-11-20T10:00:20Z', [], []), failed('2026-11-20T10:00:22Z', '2026-11-20T10:01:00Z'),
                                 state('2026-11-20T10:01:02Z', '2026-11-20T10:05:00Z', [claim], [allocation])], 'op-a-boot', '192.168.77.100', t0 + 10, t0 + 50) is None)
check('an answer before the window without the allocation clears the sample before it',
      redfish_steps.ipam_record([outage[0], state('2026-11-20T09:59:59Z', '2026-11-20T09:59:59Z', [], []), failed('2026-11-20T10:00:00Z', '2026-11-20T10:01:00Z'),
                                 state('2026-11-20T10:01:02Z', '2026-11-20T10:05:00Z', [claim], [allocation])], 'op-a-boot', '192.168.77.100', t0 + 10, t0 + 50) is None)
owners = redfish_steps.lease_owners([('192.168.77.100', 'm', t0 + 30), ('192.168.77.100', 'm', t0 + 300), ('192.168.77.101', 'm', t0 + 30)],
                                    {'op-a': ('192.168.77.100', t0, t0 + 60), 'op-b': ('192.168.77.100', t0 + 200, t0 + 400)})
check('each Kea lease belongs to the boot window holding its address', [o for _, o in owners] == [['op-a'], ['op-b'], []], str(owners))
check('run.sh accepts --synced-dhcp only with --redfish', "--synced-dhcp) lab_dhcp=synced" in (root / 'hack/multiplane/run.sh').read_text()
      and '[[ $lab_dhcp == static || $provider == redfish ]] || usage' in (root / 'hack/multiplane/run.sh').read_text())
check('the synced acceptance asserts the DHCP evidence', 'rf dhcp-synced' in (root / 'hack/multiplane/acceptance-redfish.sh').read_text())
check('synced evidence requires the DHCP phase', "markers += ('redfish-dhcp-synced: ',)" in (root / 'hack/multiplane/evidence.py').read_text()
      and "print('redfish-dhcp-synced: " in (root / 'hack/multiplane/redfish_steps.py').read_text())

base = build(root / 'config/site/redfish/base')
handoff_crd = documents((root / 'config/multiplane/coordination/crd.yaml').read_text())[0]
handoff_spec = handoff_crd['spec']['versions'][0]['schema']['openAPIV3Schema']['properties']['spec']
check('no handoff field names a credential Secret, so a forged one is refused', 'credential' not in handoff_spec.get('properties', {})
      and not handoff_spec.get('x-kubernetes-preserve-unknown-fields'), json.dumps(handoff_spec)[:300])
roles = {d['metadata']['namespace']: d for d in base if d.get('kind') == 'Role' and d['metadata']['name'] == 'fleet-site'}
check('the site gets a credential Secret by name and can list none', roles.get('fleet-site-credentials', {}).get('rules') == [{'apiGroups': [''], 'resources': ['secrets'], 'verbs': ['get']}],
      json.dumps(roles.get('fleet-site-credentials', {}).get('rules')))
check('the site gets only its own media identity Secret', roles.get('fleet-site-worker-identity', {}).get('rules') == [
    {'apiGroups': [''], 'resources': ['secrets'], 'resourceNames': ['fleet-site-worker-media'], 'verbs': ['get']}], json.dumps(roles.get('fleet-site-worker-identity', {}).get('rules')))
check('the site holds no Secret permission where it runs or receives handoffs', not any('secrets' in r.get('resources', []) for ns in ('fleet-site', 'fleet-coordination')
                                                                                        for r in roles.get(ns, {}).get('rules', [])))
check('the Redfish base claims no volume and admits no worker', not any(d.get('kind') in ('PersistentVolumeClaim', 'StorageClass', 'ValidatingAdmissionPolicy', 'ClusterRole') for d in base),
      str(sorted({d.get('kind') for d in base})))
check('no Secret in any Redfish overlay', not any(d.get('kind') == 'Secret' for d in base + services + synced_services))

# A staged Redfish revision points the cell's site layers at the overlays.
with tempfile.TemporaryDirectory() as tmp:
    s = pathlib.Path(tmp) / 'state'
    (s / 'flux-tools').mkdir(parents=True)
    (s / 'evidence').mkdir()
    (s / 'prefix').write_text('fleet-mp-0000abcd\n')
    # The same stand-in for the release install.yaml that test-flux.py uses.
    fake = 'apiVersion: v1\nkind: Namespace\nmetadata: {name: flux-system}\n'
    for name in ('source-controller', 'kustomize-controller', 'helm-controller', 'notification-controller', 'image-automation-controller',
                 'image-reflector-controller', 'source-watcher'):
        fake += '---\napiVersion: apps/v1\nkind: Deployment\nmetadata: {name: %s, namespace: flux-system}\nspec:\n  template:\n    spec:\n      containers:\n        - {name: manager, image: ghcr.io/fluxcd/%s:v0, args: []}\n' % (name, name)
    fake += '---\napiVersion: v1\nkind: Service\nmetadata: {name: source-watcher, namespace: flux-system}\n'
    (s / 'flux-tools' / 'install.yaml').write_text(fake)
    flux.INSTALL_SHA256 = flux.sha256(s / 'flux-tools' / 'install.yaml')
    (s / 'gitops-environment.json').write_text(json.dumps({'registryHost': 'fleet-mp-0000abcd-registry', 'registryPort': 5555, 'karmadaPort': 1, 'cell': 'fleet-mp-0000abcd-cell',
                                                           'cellEndpoint': 'https://x:6443', 'siteImage': 'r/fleet-site@sha256:' + 'a' * 64, 'siteImageDigest': 'sha256:' + 'a' * 64,
                                                           'bmcImage': 'r/fleet-bmc@sha256:' + 'b' * 64, 'bmcImageDigest': 'sha256:' + 'b' * 64}))
    args = argparse.Namespace(state=str(s), root=str(root), revision=2, site='off', delivery_methods='', purpose='test', cluster=[], timeout=5)
    check('stage a Redfish revision', flux.stage(args) == 0)
    cell = subprocess.run(['kustomize', 'build', str(s / 'gitops/r2/environment/cell')], text=True, capture_output=True).stdout
    for layer in ('base', 'services'):
        check('cell %s layer uses the Redfish overlay' % layer, 'path: ./config/site/redfish/' + layer in cell)
    check('Redfish environment values defined', 'FLEET_BMC_IMAGE: r/fleet-bmc@sha256:' in cell.replace('"', '') and ('FLEET_BMC_SERVICE_IP: %s' % flux.BMC_SERVICE_IP) in cell.replace('"', ''))
    used = set()
    for f in (root / 'config/site/redfish/services').glob('*.yaml'):
        used |= set(re.findall(r'\$\{(FLEET_[A-Z_]+)\}', f.read_text()))
    defined = set(re.findall(r'^  (FLEET_[A-Z_]+): ', cell, re.M))
    check('Redfish substituted variables defined', used <= defined, str(sorted(used - defined)))
    # The same revision with synchronized lab DHCP selects the synced
    # services and keeps the Redfish base.
    os.environ['FLEET_LAB_DHCP'] = 'synced'
    importlib.reload(flux)
    flux.INSTALL_SHA256 = flux.sha256(s / 'flux-tools' / 'install.yaml')
    shutil.rmtree(s / 'gitops')
    check('stage a synced Redfish revision', flux.stage(args) == 0)
    cell = subprocess.run(['kustomize', 'build', str(s / 'gitops/r2/environment/cell')], text=True, capture_output=True).stdout
    check('synced cell layers use the synced overlays', 'path: ./config/site/redfish/synced/services' in cell and 'path: ./config/site/redfish/base' in cell)
    used = set()
    for f in (root / 'config/site/redfish/synced/services').glob('*.yaml'):
        used |= set(re.findall(r'\$\{(FLEET_[A-Z_]+)\}', f.read_text()))
    check('synced substituted variables defined', used <= set(re.findall(r'^  (FLEET_[A-Z_]+): ', cell, re.M)), str(sorted(used)))
    platform = subprocess.run(['kustomize', 'build', str(s / 'gitops/r2/environment/platform')], text=True, capture_output=True).stdout
    check('synced platform reconciles IPAM beside the Milo APIs', 'name: ipam-apiserver' in platform and 'path: ./config/multiplane/ipam' in platform
          and 'url: oci://ghcr.io/milo-os/ipam-kustomize' in platform and 'name: milo-provider' in platform)
    os.environ['FLEET_LAB_DHCP'] = 'static'
    importlib.reload(flux)
    flux.INSTALL_SHA256 = flux.sha256(s / 'flux-tools' / 'install.yaml')
    shutil.rmtree(s / 'gitops')
    check('stage a static Redfish revision', flux.stage(args) == 0)
    platform = subprocess.run(['kustomize', 'build', str(s / 'gitops/r2/environment/platform')], text=True, capture_output=True).stdout
    check('static platform runs no IPAM', 'ipam' not in platform and 'name: milo-provider' in platform)
check('ownership audit expects the BMC Service and the enrollment', ('services', 'fleet-site', 'fleet-site-bmc') in flux.SHARED
      and ('configmaps', 'fleet-site', 'fleet-site-redfish-enrollment') in flux.SHARED)
rendered = sorted('%s_%s_%s_%s' % (d['metadata'].get('namespace', ''), d['metadata']['name'], d['apiVersion'].rpartition('/')[0], d['kind']) for d in services)
check('the Redfish services inventory is exact', rendered == flux.LAYER_INVENTORY['flux-system/fleet-site-services'], str(rendered))

# Every Redfish phase is implemented, and the lab fault hooks stay in the lab.
sequence = (root / 'hack/multiplane/acceptance-redfish.sh').read_text()
steps = (root / 'hack/multiplane/steps.sh').read_text()
redfish_steps = (root / 'hack/multiplane/redfish_steps.py').read_text()
for name in re.findall(r'^\s*step (\S+)', sequence, re.M):
    check('step implemented: ' + name, ' %s)' % name in steps or '|%s)' % name in steps or ' %s|' % name in steps)
for name in re.findall(r'^\s*rf (\S+)', sequence, re.M):
    check('redfish step implemented: ' + name, "'%s':" % name in redfish_steps)
order = ['baseline', 'discovery-faults', 'allocate', 'dispatch', 'complete', 'release',
         'reuse', 'delivery-faults', 'deadline-admit', 'machine-delete', 'deadline-failed', 'release-b', 'deadline-released', 'boot-denials', 'isolation', 'evidence']
positions = [sequence.find(' ' + n + ' ') for n in order]
check('Redfish phase order', all(p >= 0 for p in positions) and positions == sorted(positions), str(list(zip(order, positions))))
for path in sorted(list((root / 'internal/redfish').glob('*.go')) + list((root / 'internal/site/redfishwork').glob('*.go'))):
    if not path.name.endswith('_test.go'):
        check('no lab fault hook in production code: ' + path.name, not re.search(r'\bfaults?\b|drop-response|hide-reset', path.read_text(), re.I))
adapter = (root / 'hack/redfish-lab/fleet_lab_adapter.py').read_text()
check('adapter keeps upstream unmodified (imports it)', 'import emulator' in adapter and 'COPY --from=upstream . /opt/redfish-emulator' in (root / 'hack/redfish-lab/Containerfile').read_text())
check('upstream source pinned by digest and commit', re.search(r'sha256=[0-9a-f]{64}', (root / 'hack/redfish-lab/upstream.sh').read_text()) is not None
      and '5f51d8ac48e46665a2a85242434f125aa7b25172' in (root / 'hack/redfish-lab/upstream.sh').read_text())
check('BMC base image pinned by digest', re.search(r'^FROM \S+@sha256:[0-9a-f]{64}$', (root / 'hack/redfish-lab/Containerfile').read_text(), re.M) is not None)
lock = (root / 'hack/redfish-lab/requirements.lock').read_text()
check('Python dependencies hash-pinned', all('==' in l for l in lock.splitlines() if l and not l.startswith(('#', ' '))) and lock.count('--hash=sha256:') >= 18)
check('no OpenStack dependency', not re.search(r'sushy|openstack|ironic', (lock + adapter + (root / 'hack/redfish-lab/Containerfile').read_text()).lower()))

run_sh = (root / 'hack/multiplane/run.sh').read_text()
# Isolation runs in every group; only the groups that release target A may
# require its disk zeroed and every target off.
iso = redfish_steps.split('def isolation(s):')[1].split('\ndef ')[0]
check('isolation requires a wiped target A only where a release ran', "released = harness.GROUP != 'flux'" in iso
      and "if released and a['diskSHA256']" in iso and "if released and record['runningDomains']" in iso)
# $state/provider is the Milo provider project's credential directory.
check('site provider marker does not collide with the provider project state', '"$state/site-provider"' in run_sh and '> "$state/provider"' not in run_sh)

# Every Redfish evidence marker must be printed by some phase, or the
# evidence phase fails after a fully passing run.
evidence_src = (root / 'hack/multiplane/evidence.py').read_text()
block = evidence_src.split('if REDFISH:\n    markers += (')[1].split(')\nfor marker')[0]
sources = ''.join(p.read_text() for p in list((root / 'hack/multiplane').glob('*.py')) + list((root / 'hack/multiplane').glob('*.sh')) + [root / 'cmd/fleet-multiplane/main.go']
                  if p.name != 'evidence.py')
for marker in re.findall(r"'([^']+)'", block):
    check('evidence marker is printed by a phase: ' + marker, marker in sources or marker.split(': ')[0] + ': verified' == marker)
# evidence.py calls kubectl and docker as it loads, so no offline test runs it.
# test-media.py tests harness.boot_kinds directly; this guards the one call.
check('the Redfish evidence takes its boot order from harness.boot_kinds', '    order = harness.boot_kinds(qemu)\n' in evidence_src)
teardown = (root / 'hack/multiplane/teardown.sh').read_text()
check('teardown removes the synthetic BMC credential after a pass', '"$state/redfish"' in teardown)
check('teardown removes the BMC image tags', '"$prefix-bmc-image"' in teardown and 'fleet-bmc:$prefix' in teardown)

# Discovery faults count only the probe's own audit entries. A concurrent
# reader with the same credential (discovery, the site process) shares the BMC log,
# including a mutation and a rejected request, and must not change the result.
import types  # noqa: E402
import redfish_steps as rs  # noqa: E402


def discovery_run(own_extra=None, wrong_pin_reaches=False):
    st = pathlib.Path(tempfile.mkdtemp())
    (st / 'evidence').mkdir()
    (st / 'redfish').mkdir()
    for name, value in (('bmc-password.token', 'synthetic-password\n'), ('bmc-username', 'lab-operator\n'), ('bmc-pin', 'a' * 64 + '\n')):
        (st / 'redfish' / name).write_text(value)
    log, hidden = [], set()

    def entry(client, method='GET', principal='authenticated', path='/redfish/v1/Systems/System-1'):
        return {'method': method, 'path': path, 'status': 200, 'principal': principal, 'client': client}

    def bmc(_s, *command, check=True):
        if command[-2:] == ('hide-reset', 'On'):
            hidden.add('On')
        if command[-1:] == ('clear',):
            hidden.clear()
        return types.SimpleNamespace(returncode=0, stdout='', stderr='')

    real_run = subprocess.run

    def run(command, **kw):
        if 'redfish-probe' not in command:
            return real_run(command, **kw)
        arg = dict(zip(command[2::2], command[3::2]))
        agent = 'fleet-redfish-probe/' + arg['--client-id']
        # The concurrent reader: discovery polling with the same credential.
        log.extend([entry('gofish/1.0'), entry('gofish/1.0', method='POST', path='/redfish/v1/Systems/System-1/Actions/ComputerSystem.Reset'),
                    entry('gofish/1.0', principal='rejected')])
        if arg['--pin'] != 'a' * 64:
            if wrong_pin_reaches:
                log.append(entry(agent))
            return types.SimpleNamespace(returncode=13, stdout='redfish-probe: pin mismatch\n', stderr='')
        if arg['--credentials'].endswith('probe-bad'):
            log.append(entry(agent, principal='rejected'))
            return types.SimpleNamespace(returncode=10, stdout='redfish-probe: credential rejected\n', stderr='')
        log.extend([entry(agent, path='/redfish/v1/'), entry(agent)] + [entry(agent, **x) for x in (own_extra or [])])
        want = {(rs.TARGET_A['system'], rs.TARGET_A['uuid']): 0, (rs.TARGET_B['system'], rs.TARGET_B['uuid']): 0}.get((arg['--system'], arg['--uuid']), 12)
        if want == 0 and hidden:
            want = 11
        return types.SimpleNamespace(returncode=want, stdout='redfish-probe: done\n', stderr='')

    saved = (rs.audit, rs.bmc, rs.port_forward, rs.subprocess.run)
    rs.audit = lambda _s: list(log)
    rs.bmc = bmc
    rs.port_forward = lambda _s: (types.SimpleNamespace(kill=lambda: None), 1)
    rs.subprocess.run = run
    try:
        rs.discovery_faults(st)
        return None, json.loads((st / 'evidence' / 'redfish-discovery-faults.json').read_text())
    except SystemExit as e:
        return str(e), None
    finally:
        rs.audit, rs.bmc, rs.port_forward, rs.subprocess.run = saved


err, record = discovery_run()
check('discovery faults ignore a concurrent reader', err is None and record['userAgent'].startswith('fleet-redfish-probe/')
      and record['auditRequests'] == 13 and record['rejectedRequests'] == 1, str(err or record))
err, _ = discovery_run(own_extra=[{'method': 'POST', 'path': '/redfish/v1/Systems/System-1/Actions/ComputerSystem.Reset'}])
check("discovery faults still fail on the probe's own effect", err is not None and 'issued an effect' in err, str(err))
err, _ = discovery_run(wrong_pin_reaches=True)
check('discovery faults still fail when the wrong-pin probe reaches the BMC', err is not None and 'wrong pin reached' in err, str(err))

if failures:
    print('FAIL Redfish mode tests:\n  ' + '\n  '.join(failures))
    sys.exit(1)
print('PASS Redfish mode tests')
