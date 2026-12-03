#!/usr/bin/env python3
"""Offline tests for k8s_evidence.py against a fake kubectl.

Every helper command the live acceptance uses is executed once on the success
path and on representative failure paths, so call-signature and data-shape
mistakes fail here instead of mid-run. Never contacts a cluster.
"""
import hashlib
import json
import os
import pathlib
import subprocess
import sys
import tempfile

root = pathlib.Path(sys.argv[1])
helper = root / 'hack/multiplane/k8s_evidence.py'
failures = []


def check(name, ok, detail=''):
    if not ok:
        failures.append(name + (': ' + detail if detail else ''))


FAKE = r'''#!PYTHON
import json, os, sys
a = sys.argv[1:]
world = json.load(open(os.environ['FAKE_WORLD']))
config = a[a.index('--kubeconfig') + 1]
args = [x for x in a if not x.startswith('--request-timeout')]
args = args[args.index('--kubeconfig') + 2:]
def ns():
    return args[args.index('-n') + 1] if '-n' in args else ''
def emit(v): print(json.dumps(v)); sys.exit(0)
if 'exec' in args:
    cmd = args[args.index('--') + 1:]
    # The site process answers for its own store.
    if cmd[:2] == ['fleet-multiplane', 'store'] and '-c' in args and args[args.index('-c') + 1] == 'site':
        print(world['store']); sys.exit(0)
    sys.exit(1)
if args[:1] == ['create']:
    obj = json.loads(sys.stdin.read())
    # The API refuses a handoff field it does not define.
    if 'credential' in obj.get('spec', {}) and not world.get('acceptCredential'):
        print('Error from server (BadRequest): strict decoding error: unknown field "spec.credential"', file=sys.stderr); sys.exit(1)
    if obj['metadata']['name'] in [h['metadata']['name'] for h in world['handoffs']] + world.get('created', []):
        print('Error from server (AlreadyExists): exists', file=sys.stderr); sys.exit(1)
    world.setdefault('created', []).append(obj['metadata']['name'])
    json.dump(world, open(os.environ['FAKE_WORLD'], 'w')); sys.exit(0)
if 'delete' in args:
    world.setdefault('deleted', []).append(args[args.index('delete') + 2]); json.dump(world, open(os.environ['FAKE_WORLD'], 'w')); sys.exit(0)
verb, kind = args[args.index('get') + 1], None
kind = args[args.index('get') + 1]
rest = args[args.index('get') + 2:]
name = rest[0] if rest and not rest[0].startswith('-') else None
if kind == 'machine':
    emit(world['machines'][config.split('/')[-2]])
if kind == 'machineallocationhandoffs': emit({'items': world['handoffs']})
if kind == 'machineallocationhandoff' and name not in [h['metadata']['name'] for h in world['handoffs']] + world.get('created', []) + [world['handoff']]:
    print('NotFound', file=sys.stderr); sys.exit(1)
if kind == 'machineallocationhandoff': emit({'metadata': {'name': name, 'labels': world.get('labels', {}).get(name, {})}, 'spec': {}, 'status': world.get('statuses', {}).get(name)})
sys.exit(1)
'''.replace('#!PYTHON', '#!' + sys.executable)


with tempfile.TemporaryDirectory() as tmp:
    tmp = pathlib.Path(tmp)
    bindir = tmp / 'bin'; bindir.mkdir()
    (bindir / 'kubectl').write_text(FAKE); (bindir / 'kubectl').chmod(0o755)
    state = tmp / 'state'; (state / 'evidence').mkdir(parents=True); (state / 'consumer-a').mkdir(); (state / 'consumer-b').mkdir()
    (state / 'prefix').write_text('fleet-mp-1234abcd\n')
    h = 'op-' + 'a' * 40
    (state / 'install-handoff').write_text(h + '\n')
    (state / 'cell-admin.yaml').write_text('')
    device = 'fleet-provider/synthetic-device-central-01'
    # The latest delivered assignment: the release wipe at fence 2.
    wipe = {'device': device, 'operation': {'kind': 'DeviceWipe', 'name': 'alloc-0123456789abcdef-wipe-1'}, 'fence': 2,
            'admittedAt': '2026-01-01T00:00:00Z', 'deadline': '2026-01-01T01:00:00Z', 'snapshot': {}, 'inputDigest': 'sha256:' + '0' * 64, 'inputs': {}}
    wipe_name = 'op-' + hashlib.sha256(('%s/devicewipe.alloc-0123456789abcdef-wipe-1.2' % device).encode()).hexdigest()[:40]
    install = dict(wipe, operation={'kind': 'DeviceInstallation', 'name': 'alloc-0123456789abcdef-install-0123456789ab'}, fence=1)
    install_key = 'deviceinstallation.alloc-0123456789abcdef-install-0123456789ab.1'
    done = [{'operation': install_key, 'fence': 1, 'step': step, 'state': 'Done', 'at': 'x'} for step in ('prepare-disk', 'installer-start', 'disk-verified')]
    store = {'device': device, 'fence': 2, 'stopped': 2, 'journal': done, 'results': [], 'records': {}, 'kept': {}}
    world = {'handoff': h, 'store': json.dumps(store),
             'machines': {'consumer-a': {'status': {'phase': 'Ready', 'conditions': [{'type': 'Bound', 'status': 'True'}, {'type': 'Ready', 'status': 'True'}]}},
                          'consumer-b': {'status': {'phase': 'Bound', 'conditions': [{'type': 'Bound', 'status': 'True'}]}}},
             'statuses': {h: {'observation': {'cell': 'fleet-mp-1234abcd-cell', 'result': {'phase': 'Succeeded', 'operation': install['operation'], 'fence': 1}}}},
             'handoffs': [{'metadata': {'name': h}, 'spec': {'cell': 'fleet-mp-1234abcd-cell', 'device': device, 'assignmentJSON': json.dumps(install)}},
                          {'metadata': {'name': wipe_name}, 'spec': {'cell': 'fleet-mp-1234abcd-cell', 'device': device, 'assignmentJSON': json.dumps(wipe)}}]}
    wpath = tmp / 'world.json'
    env = dict(os.environ, PATH=str(bindir) + os.pathsep + os.environ['PATH'], FAKE_WORLD=str(wpath))

    def save():
        wpath.write_text(json.dumps(world))

    def run(*args):
        save()
        r = subprocess.run([sys.executable, str(helper), args[0], str(state), *args[1:]], text=True, capture_output=True, env=env)
        world.update(json.loads(wpath.read_text()))
        return r

    # The site process ran the install to its end and published its result.
    check('await-complete sees the published result', run('await-complete', h).returncode == 0)
    r = run('record-complete', h)
    record = json.loads((state / 'evidence/install.json').read_text()) if r.returncode == 0 else {}
    check('record-complete', record.get('operationID') == install_key and record.get('resultPhase') == 'Succeeded' and record.get('installOperations') == 1, r.stderr)
    world['statuses'][h]['observation']['result']['fence'] = 2
    check('record-complete rejects a result at another fence', run('record-complete', h).returncode != 0)
    world['statuses'][h]['observation']['result'].update(fence=1, phase='Failed')
    check('await-complete fails an install the site ended otherwise', run('await-complete', h).returncode != 0)
    # Once the coordinator answered, the site forgets the result.
    world['statuses'][h] = {'observation': {'cell': 'fleet-mp-1234abcd-cell'}}
    check('record-complete needs a result or an answer', run('record-complete', h).returncode != 0)
    world['labels'] = {h: {'coordination.fleet.datumapis.com/answered': 'true'}}
    r = run('record-complete', h)
    check('record-complete accepts an answered install', r.returncode == 0 and json.loads((state / 'evidence/install.json').read_text())['answered'] is True, r.stderr)
    check('await-complete accepts an answered install', run('await-complete', h).returncode == 0)
    world['store'] = json.dumps(dict(store, journal=done[:2]))
    check('record-complete rejects an unfinished install', run('record-complete', h).returncode != 0)
    world['store'] = json.dumps(store)

    # Delivery faults: create, verify the site refused each, delete.
    world['acceptCredential'] = True
    check('delivery-faults fails when the API takes a handoff naming a credential', run('delivery-faults', 'create').returncode != 0)
    world['acceptCredential'] = False
    world['created'] = []
    r = run('delivery-faults', 'create')
    check('delivery-faults create', r.returncode == 0 and len(world.get('created', [])) == 3, r.stderr)
    faults = json.loads((state / 'fault-handoffs.json').read_text())
    check('duplicate refused by the API', faults['duplicate'] == {'handoff': wipe_name, 'refused': 'AlreadyExists'}, str(faults['duplicate']))
    check('a handoff naming another Device\'s credential is refused by the API', faults['foreign-credential']['refused'] == 'unknown field spec.credential', str(faults['foreign-credential']))
    stale = faults['stale-fence']
    check('stale fault is the same operation below the fence under its own name', stale['operation'] == 'devicewipe.alloc-0123456789abcdef-wipe-1.1' and stale['fence'] == 1
          and stale['handoff'] == 'op-' + hashlib.sha256(('%s/devicewipe.alloc-0123456789abcdef-wipe-1.1' % device).encode()).hexdigest()[:40], str(stale))
    check('faults derive from the latest assignment', faults['source']['handoff'] == wipe_name and faults['source']['fence'] == 2)
    mismatch = faults['device-mismatch']
    check('the device-mismatch fault names another Device in its assignment', mismatch['handoff'].startswith('op-') and mismatch['handoff'] != faults['stale-fence']['handoff'], str(mismatch))
    world['statuses'][stale['handoff']] = {'observation': {'cell': 'fleet-mp-1234abcd-cell', 'fence': {'seen': 2, 'stopped': 2}}}
    r = run('delivery-faults', 'verify')
    check('delivery-faults verify', r.returncode == 0, r.stderr)
    stale_result = {'device': device, 'result': {'phase': 'Failed', 'operation': wipe['operation'], 'fence': 1}}
    world['store'] = json.dumps(dict(store, results=[stale_result]))
    check('delivery-faults rejects a stored stale result', run('delivery-faults', 'verify').returncode != 0)
    world['store'] = json.dumps(dict(store, journal=done + [{'operation': stale['operation'], 'fence': 1, 'step': 'wipe', 'state': 'Intended', 'at': 'y'}]))
    check('delivery-faults rejects a journaled stale step', run('delivery-faults', 'verify').returncode != 0)
    world['store'] = json.dumps(store)
    world['statuses'][stale['handoff']]['observation']['result'] = {'phase': 'Failed'}
    check('delivery-faults rejects a published stale result', run('delivery-faults', 'verify').returncode != 0)
    del world['statuses'][stale['handoff']]['observation']['result']
    world['statuses'][faults['wrong-cell']['handoff']] = {'observation': {'cell': 'fleet-mp-1234abcd-cell'}}
    check('delivery-faults rejects a wrong-cell observation', run('delivery-faults', 'verify').returncode != 0)
    del world['statuses'][faults['wrong-cell']['handoff']]
    world['machines']['consumer-b']['status']['phase'] = 'Released'
    check('delivery-faults rejects a changed allocation', run('delivery-faults', 'verify').returncode != 0)
    world['machines']['consumer-b']['status']['phase'] = 'Bound'
    run('delivery-faults', 'verify')
    r = run('delivery-faults', 'delete')
    check('delivery-faults delete', r.returncode == 0 and sorted(world.get('deleted', [])) == sorted(faults[f]['handoff'] for f in ('wrong-cell', 'stale-fence', 'device-mismatch')), r.stderr)

    secrets = ['F' * 32, 'w' * 40]
    leaked = [p.name for p in (state / 'evidence').rglob('*') if p.is_file() and any(s in p.read_text() for s in secrets)]
    check('evidence records contain no fence or token', not leaked, str(leaked))

if failures:
    print('FAIL k8s evidence tests:\n  ' + '\n  '.join(failures))
    sys.exit(1)
print('PASS k8s evidence tests')
