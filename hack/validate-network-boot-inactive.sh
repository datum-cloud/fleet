#!/usr/bin/env bash
# Synchronized DHCP is opt in (docs/operations/boot-network.md). Renders every
# kustomization root under config/ and checks that only the opt-in roots
# listed here start any part of it: a Kea server, the reservation
# synchronizer, the reservation feed, a DHCP listener on UDP 67, a site
# enrollment or lab switch with synced DHCP, or a grant of IPAM permissions
# for boot address claims. Every other root, including every overlay an
# environment deploys, renders none of them. Each opt-in root must render one,
# so the list stays exact. No root declares a site's delivery methods: the
# fleet-site-delivery ConfigMap carries only the environment's substitutions,
# so a site offers nothing, network boot included, until its environment
# declares it.
set -euo pipefail
cd "$(dirname "$0")/.."
opt_in=(
  config/components/boot-addresses
  config/site/dhcp/component
  config/site/dhcp/example
  config/site/dhcp/feed
  config/site/dhcp/isolated
  config/site/dhcp/isolated-example
  config/site/redfish/synced/services
)
roots=$(find config \( -name kustomization.yaml -o -name kustomization.yml -o -name Kustomization \) -exec dirname {} \; | sort -u)
python3 - "${opt_in[*]}" $roots <<'PY'
import json, subprocess, sys
import yaml

opt_in = set(sys.argv[1].split())
roots = sys.argv[2:]
missing = opt_in - set(roots)
assert not missing, 'opt-in roots that do not exist: %s' % sorted(missing)


def strings(value):
    if isinstance(value, dict):
        for v in value.values():
            yield from strings(v)
    elif isinstance(value, list):
        for v in value:
            yield from strings(v)
    elif isinstance(value, str):
        yield value


def containers(value):
    if isinstance(value, dict):
        for key in ('containers', 'initContainers'):
            for c in value.get(key) or []:
                if isinstance(c, dict):
                    yield c
        for v in value.values():
            yield from containers(v)
    elif isinstance(value, list):
        for v in value:
            yield from containers(v)


def synced(text):
    # A site enrollment is JSON; a synced one names "dhcp": "synced".
    if '"dhcp"' not in text:
        return False
    try:
        return json.loads(text).get('dhcp') == 'synced'
    except (ValueError, AttributeError):
        return False


def found(doc):
    out = set()
    for c in containers(doc):
        command = [str(a) for a in (c.get('command') or []) + (c.get('args') or [])]
        text = ' '.join(command)
        names = [a.rsplit('/', 1)[-1] for a in command]
        image = str(c.get('image', '')).rsplit('/', 1)[-1]
        # By binary name, by path or inside a shell command.
        if image.startswith('kea') or 'kea-dhcp4' in text:
            out.add('Kea server')
        if 'fleet-dhcp-sync' in names or 'fleet-dhcp-sync' in text:
            out.add('reservation synchronizer')
        # The site process serves the feed once it is given the token.
        if names[:2] == ['fleet-multiplane', 'site'] and any(a.startswith('--sync-token-file') for a in command):
            out.add('reservation feed')
        for port in c.get('ports') or []:
            if 67 in (port.get('containerPort'), port.get('hostPort')) and port.get('protocol', 'TCP') == 'UDP':
                out.add('DHCP listener')
        for env in c.get('env') or []:
            if env.get('name') == 'FLEET_LAB_DHCP' and env.get('value') == 'synced':
                out.add('synced lab switch')
    kind, metadata = doc.get('kind'), doc.get('metadata') or {}
    if kind == 'Service':
        # Built alone, the feed component renders only its Service.
        if metadata.get('name') == 'fleet-site-dhcp-feed':
            out.add('reservation feed')
        for port in (doc.get('spec') or {}).get('ports') or []:
            if 67 in (port.get('port'), port.get('targetPort')) and port.get('protocol', 'TCP') == 'UDP':
                out.add('DHCP listener')
    if kind == 'ConfigMap' and (doc.get('data') or {}).get('FLEET_LAB_DHCP') == 'synced':
        out.add('synced lab switch')
    if kind == 'Role' and any(str(p).startswith('ipam.miloapis.com/') for p in (doc.get('spec') or {}).get('includedPermissions') or []):
        out.add('IPAM grant')
    if any(synced(s) for s in strings(doc)):
        out.add('synced enrollment')
    return out


failures = []
for root in roots:
    render = subprocess.run(['kustomize', 'build', root], capture_output=True, text=True)
    if render.returncode:
        failures.append('%s does not render: %s' % (root, render.stderr.strip()[-300:]))
        continue
    parts = set()
    for doc in yaml.safe_load_all(render.stdout):
        if not doc:
            continue
        parts |= found(doc)
        if doc.get('kind') == 'ConfigMap' and (doc.get('metadata') or {}).get('name') == 'fleet-site-delivery':
            methods = {**(doc.get('data') or {}), **(doc.get('binaryData') or {})}
            # The dispatch switch beside the methods is the environment's too.
            if methods != {'methods': '${FLEET_SITE_DELIVERY_METHODS}', 'dispatch': '${FLEET_SITE_DISPATCH}'}:
                failures.append('%s declares delivery methods %s; only the environment may' % (root, methods))
    if root in opt_in and not parts:
        failures.append('%s is listed as opt in but renders no synchronized DHCP' % root)
    if root not in opt_in and parts:
        failures.append('%s renders %s, which only an opt-in root may' % (root, ', '.join(sorted(parts))))
if failures:
    sys.exit('FAIL network boot inactive by default:\n  ' + '\n  '.join(failures))
print('PASS network boot inactive by default: %d roots render no synchronized DHCP or IPAM grant; only the %d opt-in roots do; no root declares delivery methods' % (len(roots) - len(opt_in), len(opt_in)))
PY
