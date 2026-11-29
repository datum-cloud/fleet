#!/usr/bin/env bash
# Synchronized DHCP is opt in (docs/operations/boot-network.md). Renders every
# kustomization root under config/ and checks that only the opt-in roots
# listed here start any part of it: a Kea server, the reservation
# synchronizer, the reservation feed, a DHCP listener on UDP 67, or a site
# enrollment with synced DHCP. Every other root, including every overlay an
# environment deploys, renders none of them. Each opt-in root must render one,
# so the list stays exact.
set -euo pipefail
cd "$(dirname "$0")/.."
opt_in=(
  config/site/dhcp/component
  config/site/dhcp/example
  config/site/dhcp/feed
  config/site/redfish/synced/graph
  config/site/redfish/synced/services
)
roots=$(find config -name kustomization.yaml -exec dirname {} \; | sort)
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
        if 'kea-dhcp4' in str(c.get('image', '')):
            out.add('Kea server')
        if any(a.endswith('fleet-dhcp-sync') for a in command):
            out.add('reservation synchronizer')
        if command[:2] == ['fleet-multiplane', 'dhcp-feed']:
            out.add('reservation feed')
    if doc.get('kind') == 'Service':
        # Built alone, the feed component renders only its Service.
        if (doc.get('metadata') or {}).get('name') == 'fleet-site-dhcp-feed':
            out.add('reservation feed')
        for port in (doc.get('spec') or {}).get('ports') or []:
            if port.get('port') == 67 and port.get('protocol', 'TCP') == 'UDP':
                out.add('DHCP listener')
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
        if doc:
            parts |= found(doc)
    if root in opt_in and not parts:
        failures.append('%s is listed as opt in but renders no synchronized DHCP' % root)
    if root not in opt_in and parts:
        failures.append('%s renders %s, which only an opt-in root may' % (root, ', '.join(sorted(parts))))
if failures:
    sys.exit('FAIL network boot inactive by default:\n  ' + '\n  '.join(failures))
print('PASS network boot inactive by default: %d roots render no synchronized DHCP; only the %d opt-in roots do' % (len(roots) - len(opt_in), len(opt_in)))
PY
