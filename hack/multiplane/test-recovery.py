#!/usr/bin/env python3
"""Offline tests for recovery_steps.py with a fake kubectl; never contacts a cluster."""
import copy
import hashlib
import json
import os
import pathlib
import subprocess
import sys
import tempfile

root = pathlib.Path(sys.argv[1])
sys.path.insert(0, str(root / 'hack/multiplane'))
import redfish_steps  # noqa: E402  (the lab targets)

failures = []

# Answers a get of one kind (in turn from a queue, the last answer repeated)
# (or an error) and a whoami from FAKE_WORLD, records a create, arms and clears a lab
# fault, prints the site store,
# and answers the site Pod's exec: the BMC audit, a disk digest (one per call
# from a queue), QEMU logs and consoles. Anything else fails.
FAKE = r'''#!PYTHON
import json, os, pathlib, sys
a = sys.argv[1:]
path = pathlib.Path(os.environ['FAKE_WORLD'])
world = json.loads(path.read_text())
if 'exec' in a:
    command = a[a.index('--') + 1:]
    if command[0] == 'cat' and command[1].endswith('audit.log'):
        entries = world['audit']
        if isinstance(entries, dict):
            entries = entries['_queue'].pop(0) if len(entries['_queue']) > 1 else entries['_queue'][0]
            path.write_text(json.dumps(world))
        print(''.join(json.dumps(e) + '\n' for e in entries), end='')
    elif command[0] == 'python3' and 'fault' in command:
        print(json.dumps({} if command[-1] == 'clear' else {'hideResetTypes': [command[-1]]}))
    elif command[:2] == ['fleet-multiplane', 'store']:
        print(json.dumps(world['store']))
    elif command[0] == 'sha256sum':
        queue = world['sha'][command[1]]
        print(queue.pop(0) if len(queue) > 1 else queue[0], command[1])
        path.write_text(json.dumps(world))
    elif command[0] == 'cat':
        sys.exit(1)
    else:
        sys.exit(1)
    sys.exit(0)
if 'whoami' in a:
    who = 'release' if 'release-project.json' in a[1] else 'recovery-operator'
    print(json.dumps({'status': {'userInfo': {'username': who}}})); sys.exit(0)
if 'create' in a:
    world.setdefault('created', []).append(json.loads(sys.stdin.read()))
    path.write_text(json.dumps(world)); sys.exit(0)
if 'get' not in a or a[a.index('get') + 1] not in world: sys.exit(1)
value = world[a[a.index('get') + 1]]
if isinstance(value, dict) and '_queue' in value:
    value = value['_queue'].pop(0) if len(value['_queue']) > 1 else value['_queue'][0]
    path.write_text(json.dumps(world))
if isinstance(value, dict) and '_error' in value:
    sys.stderr.write(value['_error'] + '\n'); sys.exit(1)
print(json.dumps(value))
'''.replace('#!PYTHON', '#!' + sys.executable)

FENCE, ALLOCATION = 9, 'alloc-b-again'
MACHINE_B = {'metadata': {'name': 'allocation', 'namespace': 'default', 'uid': 'machine-b-again'}}
ALLOCATIONS = {'items': [{'metadata': {'name': 'alloc-b', 'labels': {'fleet.datumapis.com/machine-uid': 'machine-b'}}},
                         {'metadata': {'name': ALLOCATION, 'labels': {'fleet.datumapis.com/machine-uid': 'machine-b-again'}}}]}
INSTALLED, ZERO, B_DISK = 'a' * 64, redfish_steps.zero_sha(), 'b' * 64
DEVICE = {'metadata': {'name': 'synthetic-device-central-01', 'uid': 'device-uid'}, 'spec': {'identity': {'systemUUID': redfish_steps.TARGET_A['uuid']}}}
STRANDED = {'spec': {'holder': {'type': 'Release', 'allocationRef': {'name': ALLOCATION}, 'openGates': ['Cleaning', 'Quota']}, 'fence': FENCE}}
RELEASE_WIPES = [{'metadata': {'name': '%s-wipe-%d' % (ALLOCATION, n)}, 'spec': {'step': n, 'authority': {'allocationRef': {'name': ALLOCATION}}, 'creator': {'username': 'release'}},
                  'status': {'phase': 'Failed', 'reason': 'TargetUnsupported', 'fence': FENCE - 3 + n}} for n in (1, 2, 3)]
RECOVERY_WIPE = {'metadata': {'name': 'recovery-b-1-wipe-1'}, 'spec': {'step': 1, 'recovery': {'name': 'recovery-b-1'}, 'authority': {'allocationRef': {'name': ALLOCATION}},
                 'creator': {'username': 'release'}}, 'status': {'phase': 'Succeeded', 'fence': FENCE + 1}}
ON = {'method': 'POST', 'path': '/redfish/v1/Systems/System-1/Actions/ComputerSystem.Reset', 'resetType': 'On', 'effect': 'started:network'}


def world(**changes):
    w = {'device': DEVICE, 'devicecustody': STRANDED, 'machine': MACHINE_B, 'machineallocations': ALLOCATIONS, 'devicewipes': {'items': RELEASE_WIPES}, 'audit': [{'method': 'GET', 'path': '/redfish/v1'}],
         'machineallocation': {'metadata': {'name': ALLOCATION, 'uid': 'allocation-uid'}, 'status': {'phase': 'Releasing'}},
         'serverstatus': {'status': {'stage': 'Releasing', 'health': 'NeedsAction', 'reasons': [{'reason': 'WipeFailed'}, {'reason': 'RecoveryFailed'}]}},
         'devicereleaserecovery': {'metadata': {'name': 'recovery-b-stale'}, 'status': {'phase': 'Failed', 'reason': 'HolderChanged'}},
         'sha': {redfish_steps.TARGET_A['disk']: [INSTALLED], redfish_steps.TARGET_B['disk']: [B_DISK]}}
    w.update(copy.deepcopy(changes))
    return w


def run(step, w):
    """Run one recovery step against the fake world; return the result, the
    world after it and the evidence it wrote."""
    with tempfile.TemporaryDirectory() as tmp:
        tmp = pathlib.Path(tmp)
        (tmp / 'bin').mkdir()
        kubectl = tmp / 'bin' / 'kubectl'
        kubectl.write_text(FAKE)
        kubectl.chmod(0o755)
        path = tmp / 'world.json'
        path.write_text(json.dumps(w))
        state = tmp / 'state'
        for d in ('evidence', 'redfish'):
            (state / d).mkdir(parents=True)
        (state / 'redfish' / 'recovery.json').write_text(json.dumps({'allocation': ALLOCATION, 'fence': FENCE}))
        (state / 'redfish-baseline.json').write_text(json.dumps({'targetB': {'diskSHA256': B_DISK, 'consoleLines': 0}}))
        host = state / 'fleet-multiplane-host'
        host.write_text('#!/bin/sh\n' + w.get('host', 'echo "multi-plane command failed: terminal: every wipe step of the release failed: TargetUnsupported" >&2; exit 1') + '\n')
        host.chmod(0o755)
        env = dict(os.environ, PATH='%s:%s' % (kubectl.parent, os.environ['PATH']), FAKE_WORLD=str(path), FLEET_SITE_PROVIDER='redfish')
        r = subprocess.run([sys.executable, str(root / 'hack/multiplane/recovery_steps.py'), step, str(state)], text=True, capture_output=True, env=env, timeout=120)
        name = {'released': 'release-wiped.json', 'machine': None, 'strand': 'release-strand.json', 'stale': 'release-recovery-stale.json', 'recover': 'release-recovery.json'}[step]
        evidence = state / 'evidence' / (name or 'none')
        return r, json.loads(path.read_text()), json.loads(evidence.read_text()) if evidence.exists() else None


def refused(name, step, w, why):
    r, _, evidence = run(step, w)
    if r.returncode == 0 or evidence or why not in r.stderr:
        failures.append('%s: not refused for %r: %s' % (name, why, (r.stderr or r.stdout).strip()[-300:]))


# Consumer A's ordinary release: its own first wipe Succeeded and the disk is
# zero now.
HELD_A = {'spec': {'holder': {'type': 'Allocation', 'allocationRef': {'name': 'alloc-a'}}, 'fence': 3}}
MACHINE_A = {'metadata': {'name': 'allocation', 'namespace': 'default', 'uid': 'machine-a'}}
A_RELEASED = {'metadata': {'name': 'alloc-a', 'labels': {'fleet.datumapis.com/machine-uid': 'machine-a'}}, 'status': {'phase': 'Released', 'conditions': [{'type': 'Cleaning', 'status': 'True', 'reason': 'Wiped'}]}}
A_WIPE = {'metadata': {'name': 'alloc-a-wipe-1'}, 'spec': {'step': 1, 'authority': {'allocationRef': {'name': 'alloc-a'}}, 'creator': {'username': 'release'}}, 'status': {'phase': 'Succeeded', 'fence': 4}}


def release_done(**changes):
    w = world(machine=MACHINE_A, machineallocations={'items': [A_RELEASED]}, devicewipes={'items': [A_WIPE]}, devicereleaserecoveries={'items': []},
              devicecustody={'spec': {'holder': {'type': 'None'}, 'fence': 5}}, sha={redfish_steps.TARGET_A['disk']: [ZERO], redfish_steps.TARGET_B['disk']: [B_DISK]})
    w.update(copy.deepcopy(changes))
    return w


r, _, evidence = run('released', release_done())
if r.returncode or not evidence or evidence['wipe']['name'] != 'alloc-a-wipe-1' or evidence['targetA']['diskSHA256'] != ZERO or evidence['custody']['type'] != 'None':
    failures.append('released: not accepted: %s' % (r.stderr.strip()[-300:] or evidence))
refused('released: the disk is not zeroed', 'released', release_done(sha={redfish_steps.TARGET_A['disk']: [INSTALLED], redfish_steps.TARGET_B['disk']: [B_DISK]}), 'is not all zeroes after consumer A')
refused('released: a recovery wiped it', 'released', release_done(devicewipes={'items': [dict(A_WIPE, spec=dict(A_WIPE['spec'], recovery={'name': 'r'}))]}), 'own first wipe to succeed')
refused('released: a second step', 'released', release_done(devicewipes={'items': [dict(A_WIPE, status={'phase': 'Failed'}), dict(A_WIPE, metadata={'name': 'alloc-a-wipe-2'}, spec=dict(A_WIPE['spec'], step=2))]}),
        'own first wipe to succeed')
refused('released: the wipe failed', 'released', release_done(devicewipes={'items': [dict(A_WIPE, status={'phase': 'Failed'})]}), 'own first wipe to succeed')
refused('released: recovered', 'released', release_done(machineallocations={'items': [dict(A_RELEASED, status={'phase': 'Released', 'conditions': [{'type': 'Recovered', 'reason': 'StaffRecovery'}]})]}),
        'consumer A\'s allocation is')
refused('released: still releasing', 'released', release_done(machineallocations={'items': [dict(A_RELEASED, status={'phase': 'Releasing'})]}), 'consumer A\'s allocation is')
refused('released: another creator', 'released', release_done(devicewipes={'items': [dict(A_WIPE, spec=dict(A_WIPE['spec'], creator={'username': 'someone'}))]}), 'not the release controller')
refused('released: a recovery exists', 'released', release_done(devicereleaserecoveries={'items': [{'metadata': {'name': 'r'}}]}), 'a recovery exists')
refused('released: still held', 'released', release_done(devicecustody=HELD_A), 'custody did not return the server')
refused('released: target B touched', 'released', release_done(sha={redfish_steps.TARGET_A['disk']: [ZERO], redfish_steps.TARGET_B['disk']: ['c' * 64]}), 'target B was touched')

# Consumer B's new Machine for the later cycle, created as the customer.
FREE_SERVER = {'spec': {'holder': {'type': 'None'}, 'fence': 7}}
r, after, _ = run('machine', world(machine={'_queue': [{'_error': 'Error from server (NotFound): machines "allocation" not found'}, MACHINE_B]}, devicecustody=FREE_SERVER,
                                   devicereleaserecoveries={'items': []}))
made = (after.get('created') or [{}])[0]
if r.returncode or made.get('kind') != 'Machine' or made['spec']['locationRef'] != {'name': 'local'} or 'recycle-machine: consumer-b' not in r.stdout:
    failures.append('machine: not created: %s' % (r.stderr.strip()[-300:] or made))
refused('machine: the old Machine remains', 'machine', world(machine=MACHINE_B, devicecustody=FREE_SERVER, devicereleaserecoveries={'items': []}), 'released Machine remains')
refused('machine: the server is held', 'machine', world(machine={'_queue': [{'_error': 'NotFound'}, MACHINE_B]}, devicereleaserecoveries={'items': []}), 'not free for a later cycle')

# The strand: three release wipes refused before any effect, the release
# stopped WipeFailed, and ServerStatus says so.
HELD = {'spec': {'holder': {'type': 'Allocation', 'allocationRef': {'name': ALLOCATION}}, 'fence': FENCE - 3}}
BEFORE = [{'method': 'GET', 'path': '/redfish/v1'}]
STOPPED = {'metadata': {'name': ALLOCATION, 'uid': 'allocation-uid'}, 'status': {'phase': 'Releasing', 'conditions': [{'type': 'Cleaning', 'status': 'False', 'reason': 'WipeFailed'}]}}


def stranding(**changes):
    w = world(devicecustody={'_queue': [HELD, STRANDED]}, devicereleaserecoveries={'items': []}, devicewipes={'_queue': [{'items': []}, {'items': RELEASE_WIPES}]},
              machineallocation=STOPPED, audit={'_queue': [BEFORE, BEFORE]}, store={'fence': FENCE, 'journal': []},
              serverstatus={'status': {'stage': 'Releasing', 'health': 'NeedsAction', 'reasons': [{'reason': 'WipeFailed'}]}})
    w.update(copy.deepcopy(changes))
    return w


r, _, evidence = run('strand', stranding())
if r.returncode or not evidence or [w['reason'] for w in evidence['wipes']] != ['TargetUnsupported'] * 3 or evidence['fault']['cleared'] != {} or evidence['custody']['type'] != 'Release':
    failures.append('strand: not accepted: %s' % (r.stderr.strip()[-300:] or evidence))
refused('strand: the release finished', 'strand', stranding(host='exit 0'), 'did not stop with WipeFailed')
refused('strand: two steps', 'strand', stranding(devicewipes={'_queue': [{'items': []}, {'items': RELEASE_WIPES[:2]}]}), 'wipe steps')
refused('strand: a wipe ran', 'strand', stranding(devicewipes={'_queue': [{'items': []}, {'items': RELEASE_WIPES[:2] + [dict(RELEASE_WIPES[2], status={'phase': 'Succeeded', 'fence': FENCE})]}]}),
        'did not end Failed')
refused('strand: a BMC effect', 'strand', stranding(audit={'_queue': [BEFORE, BEFORE + [ON]]}), 'a refused wipe reached the BMC')
refused('strand: a journaled wipe', 'strand', stranding(store={'fence': FENCE, 'journal': [{'operation': 'devicewipe.%s-wipe-1.%d' % (ALLOCATION, FENCE - 2), 'fence': FENCE - 2, 'step': 'wipe-power-off', 'state': 'Done'}]}),
        'the site journaled a refused wipe')
refused('strand: still held', 'strand', stranding(devicecustody=HELD), 'does not hold the stopped release')
refused('strand: another allocation', 'strand', stranding(machineallocations={'items': [dict(ALLOCATIONS['items'][1], metadata=dict(ALLOCATIONS['items'][1]['metadata'], name='alloc-other'))]}),
        'not held idle for consumer B')

# The stale recovery: refused with HolderChanged at an earlier fence, nothing
# changed and nothing ran.
r, after, evidence = run('stale', world())
created = (after.get('created') or [{}])[0]
spec, labels = created.get('spec', {}), created.get('metadata', {}).get('labels', {})
if r.returncode or not evidence or evidence['reason'] != 'HolderChanged' or spec.get('expectedFence') != FENCE - 1 or spec.get('expectedHolder') != 'Release':
    failures.append('stale: not accepted as refused: %s' % (r.stderr.strip()[-300:] or evidence))
if labels != {'fleet.datumapis.com/device-uid': 'device-uid', 'fleet.datumapis.com/allocation-uid': 'allocation-uid'} or spec.get('creator') != {'username': 'recovery-operator'} \
        or not spec.get('authority', {}).get('serviceRequest', {}).get('reason') or spec.get('allocationRef') != {'name': ALLOCATION} \
        or spec.get('expectedSystemUUID') != redfish_steps.TARGET_A['uuid']:
    failures.append('stale: the recovery is not the operator\'s staff request for the Device and allocation: %s' % created)
refused('stale: accepted', 'stale', world(devicereleaserecovery={'metadata': {}, 'status': {'phase': 'Failed', 'reason': 'HolderChanged', 'acceptance': {'fence': FENCE - 1}}}), 'was not refused with HolderChanged')
refused('stale: another reason', 'stale', world(devicereleaserecovery={'metadata': {}, 'status': {'phase': 'Failed', 'reason': 'NotStranded'}}), 'was not refused with HolderChanged')
refused('stale: a wipe ran', 'stale', world(devicewipes={'items': RELEASE_WIPES + [dict(RECOVERY_WIPE, spec=dict(RECOVERY_WIPE['spec'], recovery={'name': 'recovery-b-stale'}))]}),
        'a wipe was created for the stale recovery')
refused('stale: a BMC effect', 'stale', world(audit={'_queue': [[ON], [ON, ON]]}), 'the BMC received an effect')

# The recovery: Succeeded with its own wipe, the disk zeroed, custody free and
# the allocation Released and Recovered.
SUCCEEDED = {'metadata': {'name': 'recovery-b-1'}, 'status': {'phase': 'Succeeded', 'reason': 'Released', 'wipes': [{'name': 'recovery-b-1-wipe-1', 'step': 1, 'phase': 'Succeeded'}],
                                                              'acceptance': {'states': ['WipeFailed'], 'holder': 'Release', 'fence': FENCE, 'allocationPhase': 'Releasing'}}}
RECOVERED = {'metadata': {'name': ALLOCATION, 'uid': 'allocation-uid'}, 'status': {'phase': 'Released', 'conditions': [{'type': 'Recovered', 'status': 'True', 'reason': 'StaffRecovery'}]}}
FREE = {'spec': {'holder': {'type': 'None'}, 'fence': FENCE + 2}}
AFTER_ON = BEFORE + [ON]


def recovered(**changes):
    """A world in which the recovery already ended as asked, so the step reads
    its outcome at once. Custody is read twice before the recovery is created
    and is free afterwards. The audit's first entry is before the mark."""
    w = world(devicecustody={'_queue': [STRANDED, STRANDED, FREE]}, devicereleaserecovery=SUCCEEDED, devicewipes={'items': RELEASE_WIPES + [RECOVERY_WIPE]}, machineallocation=RECOVERED, audit={'_queue': [BEFORE, AFTER_ON]},
              serverstatus={'status': {'stage': 'Offered', 'health': 'OK', 'heldBy': {'type': 'None'}}},
              sha={redfish_steps.TARGET_A['disk']: [INSTALLED, ZERO], redfish_steps.TARGET_B['disk']: [B_DISK]})
    w.update(copy.deepcopy(changes))
    return w


r, after, evidence = run('recover', recovered())
created = (after.get('created') or [{}])[0].get('spec', {})
if r.returncode or not evidence or created.get('expectedFence') != FENCE or evidence['targetA']['diskSHA256After'] != ZERO or evidence['targetA']['onRequests'] != 1 \
        or evidence['custody']['type'] != 'None' or evidence['allocation']['recovered'] != 'StaffRecovery' or evidence['wipes'][0]['name'] != 'recovery-b-1-wipe-1':
    failures.append('recover: not accepted: %s' % (r.stderr.strip()[-300:] or evidence))
refused('recover: custody stays held', 'recover', recovered(devicecustody=STRANDED), 'custody did not return the server')
refused('recover: the disk is not zeroed', 'recover', recovered(sha={redfish_steps.TARGET_A['disk']: [INSTALLED, INSTALLED], redfish_steps.TARGET_B['disk']: [B_DISK]}), 'is not all zeroes after')
refused('recover: target B touched', 'recover', recovered(sha={redfish_steps.TARGET_A['disk']: [INSTALLED, ZERO], redfish_steps.TARGET_B['disk']: ['c' * 64]}), 'target B was touched')
refused('recover: an effect on target B', 'recover', recovered(audit={'_queue': [BEFORE, AFTER_ON + [dict(ON, path='/redfish/v1/Systems/System-2/Actions/ComputerSystem.Reset')]]}), 'all to target A')
refused('recover: no On', 'recover', recovered(audit={'_queue': [BEFORE, BEFORE]}), 'one effective On per recovery wipe')
refused('recover: still stranded', 'recover', recovered(machineallocation=dict(RECOVERED, status={'phase': 'Releasing', 'conditions': RECOVERED['status']['conditions']})), 'not Released and Recovered')
refused('recover: failed', 'recover', recovered(devicereleaserecovery=dict(SUCCEEDED, status=dict(SUCCEEDED['status'], phase='Failed', reason='WipeFailed'))), 'the recovery ended Failed')
refused('recover: another state', 'recover', recovered(devicereleaserecovery=dict(SUCCEEDED, status=dict(SUCCEEDED['status'], acceptance=dict(SUCCEEDED['status']['acceptance'], states=['CustodyLost'])))),
        'the recovery accepted')
refused('recover: four wipes', 'recover', recovered(devicewipes={'items': RELEASE_WIPES + [dict(RECOVERY_WIPE, metadata={'name': 'recovery-b-1-wipe-%d' % n}, spec=dict(RECOVERY_WIPE['spec'], step=n)) for n in (1, 2, 3, 4)]}),
        'expected one to 3 recovery wipes')
refused('recover: a release wipe', 'recover', recovered(devicewipes={'items': RELEASE_WIPES + [dict(RECOVERY_WIPE, spec=dict(RECOVERY_WIPE['spec'], creator={'username': 'recovery-operator'}))]}),
        'is not the release controller\'s')
refused('recover: already zero', 'recover', recovered(sha={redfish_steps.TARGET_A['disk']: [ZERO], redfish_steps.TARGET_B['disk']: [B_DISK]}), 'all zeroes before the recovery')

if failures:
    sys.exit('\n'.join('FAIL ' + f for f in failures))
print('PASS recovery step tests')
