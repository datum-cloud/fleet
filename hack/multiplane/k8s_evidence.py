#!/usr/bin/env python3
"""Cell site observation, delivery fault injection and sanitized execution records.

Every call goes through the selected cell's API with its bootstrap kubeconfig.
Records keep names, UIDs, fences, phases, exit codes and conditions only: never
assignment inputs, journal payloads, boot capabilities or tokens.
"""
import datetime
import hashlib
import json
import os
import pathlib
import subprocess
import sys
import time

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
import harness  # noqa: E402  (site store view)

NS, SITE, CREDENTIALS = 'fleet-coordination', 'fleet-site', 'fleet-site-credentials'
IDENTITY, IDENTITY_SECRET = 'fleet-site-worker-identity', 'fleet-site-worker-media'
BMC_CREDENTIAL_KEYS = ['password', 'tlsPublicKeySHA256', 'username']
LIBVIRT = 'qemu:///system?socket=/run/fleet-libvirt/libvirt-sock'
REDFISH = os.environ.get('FLEET_SITE_PROVIDER') == 'redfish'
CELL_LABEL, ROLE_LABEL = 'coordination.fleet.datumapis.com/cell', 'coordination.fleet.datumapis.com/role'


def now():
    return datetime.datetime.now(datetime.timezone.utc).isoformat()


def kubectl(state, *args, input=None, check=True, config='cell-admin.yaml'):
    r = subprocess.run(['kubectl', '--kubeconfig', str(pathlib.Path(state) / config), '--request-timeout=20s', *args],
                       input=input, text=True, capture_output=True)
    if check and r.returncode:
        raise SystemExit('kubectl %s failed: %s' % (' '.join(args[:4]), r.stderr.strip()[:300]))
    return r


def get(state, *args, config='cell-admin.yaml'):
    return json.loads(kubectl(state, *args, '-o', 'json', config=config).stdout)


def evidence(state):
    return pathlib.Path(state) / 'evidence'


def write(path, value):
    pathlib.Path(path).write_text(json.dumps(value, indent=2, sort_keys=True) + '\n')


def assignment_name(assignment):
    """internal/coordination.AssignmentName: the only name an assignment's handoff may have."""
    key = harness.operation_key(assignment['operation']['kind'], assignment['operation']['name'], assignment['fence'])
    return 'op-' + hashlib.sha256(('%s/%s' % (assignment['device'], key)).encode()).hexdigest()[:40]


def observation(state, name):
    return (get(state, '-n', NS, 'get', 'machineallocationhandoff', name).get('status') or {}).get('observation')


DEVICE = 'fleet-provider/synthetic-device-central-01'
OTHER_DEVICE = 'fleet-provider/synthetic-device-central-02'


def credential_name(device):
    """The only name a Device's credential Secret may have at the site."""
    return 'bmc-' + hashlib.sha256(device.encode()).hexdigest()[:20]


def answered(state, name):
    labels = get(state, '-n', NS, 'get', 'machineallocationhandoff', name)['metadata'].get('labels', {})
    return labels.get('coordination.fleet.datumapis.com/answered') == 'true'


def await_complete(state, name, timeout=2400):
    """Wait until the site process ended the install: it published a result,
    or the coordinator already answered one. Anything but Succeeded fails."""
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        result = (observation(state, name) or {}).get('result') or {}
        if result.get('phase') == 'Succeeded' or (not result and answered(state, name)):
            return
        if result:
            raise SystemExit('the site ended the install %s: %s' % (result.get('phase'), result.get('reason')))
        time.sleep(5)
    raise SystemExit('the site did not finish the install in %ds' % timeout)


def record_complete(state, name):
    """The site process ran the one delivered install to its end: the Device's
    journal holds one finished installation, and the handoff carries its
    stored result, Succeeded at its fence."""
    store, _ = harness.site_store(state)
    done = [o for o in harness.sanitized_operations(store) if o['kind'] == 'DeviceInstallation']
    if len(done) != 1 or not done[0]['done']:
        raise SystemExit('expected one finished install in the site journal: %s' % done)
    # The site forgets a result once the coordinator answered it; until then
    # the handoff carries it.
    result = (observation(state, name) or {}).get('result') or {}
    operation = result.get('operation', {})
    if result and (result.get('phase') != 'Succeeded' or harness.operation_key(operation.get('kind', ''), operation.get('name', ''), result.get('fence', 0)) != done[0]['operation'] or result.get('fence') != done[0]['fence']):
        raise SystemExit('the published result is not the journaled install Succeeded at its fence')
    if not result and not answered(state, name):
        raise SystemExit('the finished install has neither a published result nor an answer')
    write(evidence(state) / 'install.json', {'observedAt': now(), 'handoff': name, 'operationID': done[0]['operation'], 'fence': done[0]['fence'], 'domain': done[0]['domain'],
                                             'steps': done[0]['steps'], 'resultPhase': result.get('phase'), 'answered': not result, 'installOperations': len(done),
                                             'ranBy': 'the cell site process, from the delivered handoff'})


FAULTS = ('duplicate', 'wrong-cell', 'stale-fence')
# Faults delivered to the cell; the duplicate never exists.
DELIVERED_FAULTS = ('wrong-cell', 'stale-fence', 'device-mismatch')


def handoff(name, cell, spec, fault):
    return {'apiVersion': 'coordination.fleet.datumapis.com/v1alpha1', 'kind': 'MachineAllocationHandoff',
            'metadata': {'name': name, 'namespace': NS, 'labels': {CELL_LABEL: cell, ROLE_LABEL: 'assignment', 'fleet.datumapis.com/fault': fault}}, 'spec': spec}


def delivery_faults(state, action):
    """Each fault derives from the latest delivered assignment, whose fence is
    the Device's stored fence: a duplicate of it, the same assignment for
    another cell, the same operation below that fence, a handoff that names
    another Device's credential Secret, and a handoff whose assignment names
    another Device than the handoff does."""
    s = pathlib.Path(state)
    cell = (s / 'prefix').read_text().strip() + '-cell'
    private = s / 'fault-handoffs.json'
    if action == 'create':
        handoffs = get(state, '-n', NS, 'get', 'machineallocationhandoffs', '-l', '%s=%s,%s=assignment' % (CELL_LABEL, cell, ROLE_LABEL))['items']
        if not handoffs:
            raise SystemExit('no delivered assignment to derive faults from')
        source = max(handoffs, key=lambda h: json.loads(h['spec']['assignmentJSON'])['fence'])
        assignment = json.loads(source['spec']['assignmentJSON'])
        if source['metadata']['name'] != assignment_name(assignment) or assignment['fence'] < 2:
            raise SystemExit('the stale-fence fault needs a delivered assignment under its own name with a fence of at least 2')
        faults = {}
        # The same assignment again: its name is fixed by its contents, so the API refuses it.
        dup = handoff(source['metadata']['name'], cell, source['spec'], 'duplicate')
        r = kubectl(state, 'create', '-f', '-', input=json.dumps(dup), check=False)
        if r.returncode == 0 or 'AlreadyExists' not in r.stderr:
            raise SystemExit('a duplicate assignment was not refused as AlreadyExists: ' + r.stderr[:200])
        faults['duplicate'] = {'handoff': source['metadata']['name'], 'refused': 'AlreadyExists'}
        # Selected by the cell label, but the handoff names another cell.
        wrong = dict(assignment, operation=dict(assignment['operation'], name=assignment['operation']['name'] + '-fault-wrong-cell'))
        faults['wrong-cell'] = {'handoff': assignment_name(wrong), 'spec': {'cell': 'remote-elsewhere-cell', 'device': assignment['device'],
                                                                          'assignmentJSON': json.dumps(wrong, separators=(',', ':'))}}
        # Well-formed for this cell under its own name, but below the stored fence.
        stale = dict(assignment, fence=assignment['fence'] - 1)
        faults['stale-fence'] = {'handoff': assignment_name(stale), 'operation': harness.operation_key(stale['operation']['kind'], stale['operation']['name'], stale['fence']), 'fence': stale['fence'],
                                 'spec': {'cell': cell, 'device': assignment['device'], 'assignmentJSON': json.dumps(stale, separators=(',', ':'))}}
        # The handoff names this Device, but its assignment names another, below
        # the stored fence. The site refuses it before reading any credential.
        mismatched = dict(assignment, device=OTHER_DEVICE, fence=assignment['fence'] - 1,
                          operation=dict(assignment['operation'], name=assignment['operation']['name'] + '-fault-device'))
        faults['device-mismatch'] = {'handoff': assignment_name(mismatched), 'spec': {'cell': cell, 'device': assignment['device'],
                                                                                    'assignmentJSON': json.dumps(mismatched, separators=(',', ':'))}}
        for fault in DELIVERED_FAULTS:
            f = faults[fault]
            kubectl(state, 'create', '-f', '-', input=json.dumps(handoff(f['handoff'], cell, f.pop('spec'), fault)))
        # A forged handoff naming another Device's credential Secret. No handoff
        # field may name a Secret, so the API refuses it.
        foreign = dict(assignment, fence=assignment['fence'] - 1, operation=dict(assignment['operation'], name=assignment['operation']['name'] + '-fault-credential'))
        forged = handoff(assignment_name(foreign), cell, {'cell': cell, 'device': assignment['device'], 'assignmentJSON': json.dumps(foreign, separators=(',', ':')),
                                                          'credential': credential_name(OTHER_DEVICE)}, 'foreign-credential')
        r = kubectl(state, 'create', '--validate=strict', '-f', '-', input=json.dumps(forged), check=False)
        if r.returncode == 0:
            raise SystemExit('a handoff naming another Device\'s credential Secret was accepted')
        if 'unknown field' not in r.stderr or 'credential' not in r.stderr:
            raise SystemExit('a handoff naming a credential Secret was refused for another reason: ' + r.stderr[:200])
        if kubectl(state, '-n', NS, 'get', 'machineallocationhandoff', assignment_name(foreign), check=False).returncode == 0:
            raise SystemExit('the refused credential handoff exists')
        faults['foreign-credential'] = {'handoff': assignment_name(foreign), 'refused': 'unknown field spec.credential'}
        faults['source'] = {'handoff': source['metadata']['name'], 'operation': assignment['operation'], 'fence': assignment['fence']}
        write(private, faults)
        return
    faults = json.loads(private.read_text())
    if action == 'verify':
        record = {'observedAt': now(), 'source': faults['source'], 'faults': {'duplicate': faults['duplicate'], 'foreign-credential': faults['foreign-credential']}}
        store, results = harness.site_store(state)
        journaled = {e['operation'] for e in (store or {}).get('journal') or []}
        for fault in DELIVERED_FAULTS:
            name = faults[fault]['handoff']
            seen = observation(state, name)
            if fault == 'wrong-cell' and seen:
                raise SystemExit('the wrong-cell handoff gained an observation')
            if (seen or {}).get('result'):
                raise SystemExit('the %s handoff gained a result' % fault)
            record['faults'][fault] = {'handoff': name, 'observedFence': (seen or {}).get('fence'), 'result': None}
        # The stale-fence fault is the source operation one fence lower: the
        # site journaled no step and stored no result under that key.
        stale = faults['stale-fence']['operation']
        if stale in journaled:
            raise SystemExit('the site journaled a step for the stale-fence assignment')
        if any(harness.operation_key(r['result']['operation']['kind'], r['result']['operation']['name'], r['result']['fence']) == stale for r in results):
            raise SystemExit('the site stored a result for the stale-fence assignment')
        machine = get(state, '-n', 'default', 'get', 'machine', 'allocation', config='consumer-b/management-project.json')
        conds = {c['type']: c['status'] for c in machine.get('status', {}).get('conditions', [])}
        if machine.get('status', {}).get('phase') != 'Bound' or conds.get('Bound') != 'True':
            raise SystemExit('refused deliveries changed consumer-b allocation: %s' % machine.get('status'))
        record.update(siteStoreUnchanged=True, staleResultStored=False, consumerBStillBound=True)
        write(evidence(state) / 'delivery-faults.json', record)
        return
    for name in [faults[f]['handoff'] for f in DELIVERED_FAULTS]:
        kubectl(state, '-n', NS, 'delete', 'machineallocationhandoff', name, '--wait=true')


def main():
    cmd, state, *rest = sys.argv[1:]
    if cmd == 'await-complete':
        await_complete(state, rest[0])
    elif cmd == 'record-complete':
        record_complete(state, rest[0])
    elif cmd == 'delivery-faults':
        delivery_faults(state, rest[0])
    else:
        raise SystemExit('unknown command ' + cmd)


if __name__ == '__main__':
    main()
