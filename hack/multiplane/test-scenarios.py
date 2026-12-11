#!/usr/bin/env python3
"""Offline tests for scenarios.py with a fake kubectl; never contacts a cluster."""
import json
import os
import pathlib
import subprocess
import sys
import tempfile

root = pathlib.Path(sys.argv[1])
failures = []

# Answers a get of one kind from FAKE_WORLD, and refuses everything else, the
# site store's exec included.
FAKE = r'''#!PYTHON
import json, os, sys
a = sys.argv[1:]
world = json.load(open(os.environ['FAKE_WORLD']))
if 'get' not in a or a[a.index('get') + 1] not in world: sys.exit(1)
print(json.dumps(world[a[a.index('get') + 1]]))
'''.replace('#!PYTHON', '#!' + sys.executable)

FENCE = 4  # the fence the deadline installation was admitted at
INSTALL = {'kind': 'DeviceInstallation', 'name': 'install', 'fence': FENCE}
ENDED = {'phase': 'Failed', 'reason': 'DeadlineExceeded', 'fence': FENCE}


def deadline_failed(fence, holder='Release', active=None):
    """Run the deadline-failed check against custody in this state, after the
    installation ended Failed at its deadline and its site stopped."""
    with tempfile.TemporaryDirectory() as tmp:
        tmp = pathlib.Path(tmp)
        (tmp / 'bin').mkdir()
        kubectl = tmp / 'bin' / 'kubectl'
        kubectl.write_text(FAKE)
        kubectl.chmod(0o755)
        world = tmp / 'world.json'
        world.write_text(json.dumps({
            'deviceinstallation': {'kind': INSTALL['kind'], 'metadata': {'name': INSTALL['name']}, 'status': dict(ENDED, admission={'fence': FENCE})},
            'devicecustody': {'spec': {'fence': fence, 'holder': {'type': holder}, 'activeOperation': active}},
            'machineallocationhandoff': {'metadata': {}, 'status': {'observation': {'result': ENDED}}}}))
        state = tmp / 'state'
        (state / 'evidence').mkdir(parents=True)
        (state / 'deadline-install.json').write_text(json.dumps({'name': INSTALL['name'], 'key': 'deviceinstallation.install.%d' % FENCE, 'handoff': 'handoff'}))
        env = dict(os.environ, PATH='%s:%s' % (kubectl.parent, os.environ['PATH']), FAKE_WORLD=str(world))
        r = subprocess.run([sys.executable, str(root / 'hack/multiplane/scenarios.py'), 'deadline-failed', str(state)], text=True, capture_output=True, env=env, timeout=60)
        record = state / 'deadline-failed.json'
        return r, json.loads(record.read_text()) if record.exists() else None


for name, fence in {'the site reports the deadline first, at an unchanged fence': FENCE,
                    'the coordinator expires the installation and raises the fence': FENCE + 1}.items():
    result, record = deadline_failed(fence)
    if result.returncode or record['fence'] != FENCE or record['custodyFence'] != fence:
        failures.append('%s: refused: %s' % (name, result.stderr.strip() or record))

for name, custody in {'a custody fence below the installation': {'fence': FENCE - 1},
                      'an installation still active': {'fence': FENCE, 'active': INSTALL},
                      'custody that dropped the release': {'fence': FENCE, 'holder': 'None'}}.items():
    result, record = deadline_failed(**custody)
    if not result.returncode or record or 'custody did not end the installation and keep the release' not in result.stderr:
        failures.append('%s: not refused: %s' % (name, result.stderr.strip() or record))

if failures:
    sys.exit('\n'.join('FAIL ' + f for f in failures))
print('PASS scenario tests')
