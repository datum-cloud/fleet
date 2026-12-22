#!/usr/bin/env python3
"""Redfish-mode release cleanup and recovery of a stranded server
(hack/multiplane/run.sh --redfish).

Consumer A's release cleans the server the ordinary way. A later cycle of
the same server, for consumer B's new Machine, is stranded and then
recovered with a staff DeviceReleaseRecovery, which the coordinator
process's recoverer consumes as the release controller.

  released  consumer A's release wiped target A with its own first wipe,
            not a recovery's: the disk is all zeroes, custody is free and
            target B is untouched
  machine   consumer B, whose Machine was deleted and released, creates a
            new one for the later cycle
  strand    with the lab BMC hiding ResetType On, every release wipe of
            consumer B's new allocation is refused before any effect, until
            the release stops WipeFailed after its three steps; ServerStatus
            reports the server stranded. The fault is lifted.
  stale     a recovery that expects an earlier fence is refused with
            HolderChanged, and nothing changes or runs
  recover   the recovery operator's recovery wipes target A with its own
            wipes and releases it: target A's disk is all zeroes, custody is
            free, the allocation is Released and Recovered, and target B is
            untouched

Each writes a sanitized evidence record and prints one line. Reads use the
provider's bootstrap credential; only the recovery operator creates
recoveries, and only the customer creates its Machine.
"""
import json
import pathlib
import subprocess
import sys

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
import harness  # noqa: E402  (site store view)
import redfish_steps as rf  # noqa: E402  (lab BMC, targets and audit)
import scenarios  # noqa: E402  (provider reads and evidence)

NS, DEVICE = scenarios.PROVIDER_NS, scenarios.DEVICE
OPERATOR = 'provider/recovery-operator-project.json'
RECOVERY, STALE = 'recovery-b-1', 'recovery-b-stale'
MACHINE = {'apiVersion': 'metal.datumapis.com/v1alpha1', 'kind': 'Machine', 'metadata': {'name': 'allocation', 'namespace': 'default'},
           'spec': {'machineClassRef': {'name': 'local-class'}, 'machineProfileRef': {'name': 'local-profile'}, 'locationRef': {'name': 'local'}}}
# What a release's last wipe and a stopped release say (internal/allocation).
WIPE_FAILED = 'every wipe step of the release failed'
MAX_WIPE_STEPS = 3
# The ServerStatus reasons of a server kept out of use by its release or a
# recovery of it (internal/serverstatus).
STRANDED = ('WipeFailed', 'Recovering', 'RecoveryFailed')
ADAPTER = '/opt/fleet-lab/fleet_lab_adapter.py'


def die(message):
    raise SystemExit(message)


def provider(s, *args):
    return scenarios.provider(s, *args)


def custody(s):
    return scenarios.custody(s)


def recovery(s, name):
    return provider(s, 'get', 'devicereleaserecovery', name)


def condition(obj, kind):
    return next((c for c in (obj.get('status') or {}).get('conditions') or [] if c['type'] == kind), None)


def recorded(s):
    return json.loads((s / 'redfish' / 'recovery.json').read_text())


def own_wipes(s, name):
    """The DeviceWipes a recovery made."""
    return sorted((w for w in scenarios.items(s, 'devicewipes') if (w['spec'].get('recovery') or {}).get('name') == name), key=lambda w: w['spec']['step'])


def summary(s):
    """The server's ServerStatus summary, or None before the projector wrote one."""
    r = scenarios.kubectl(s, 'provider/bootstrap-project.json', '-n', NS, 'get', 'serverstatus', DEVICE, '-o', 'json', check=False)
    return (json.loads(r.stdout).get('status') or {}) if r.returncode == 0 else None


def reasons(status):
    return [r['reason'] for r in (status or {}).get('reasons') or []]


def held(spec):
    holder = spec['holder']
    return {'type': holder['type'], 'allocation': (holder.get('allocationRef') or {}).get('name'), 'openGates': holder.get('openGates', []),
            'recovery': (holder.get('recovery') or {}).get('name'), 'fence': spec.get('fence', 0), 'activeOperation': (spec.get('activeOperation') or {}).get('name')}


def fault(s, *args):
    """Arm or clear a lab BMC fault through the adapter's fault file."""
    return json.loads(rf.bmc(s, 'python3', ADAPTER, 'fault', *args).stdout.strip().splitlines()[-1])


def strand(s):
    spec = custody(s)['spec']
    allocation = (spec['holder'].get('allocationRef') or {}).get('name')
    if spec['holder']['type'] != 'Allocation' or not allocation or spec.get('activeOperation') or allocation != machine_allocation(s, 'consumer-b')['metadata']['name']:
        die('the Device is not held idle for consumer B\'s new allocation: %s' % held(spec))
    if scenarios.items(s, 'devicereleaserecoveries') or scenarios.wipes_for(s, allocation):
        die('a recovery or a wipe exists before the release')
    mark = len(rf.audit(s))
    # The lab BMC stops advertising ResetType On: the site refuses each wipe
    # when it checks the System, before it sends anything.
    armed = fault(s, 'hide-reset', 'On')
    try:
        r = subprocess.run([str(s / 'fleet-multiplane-host'), 'release-b', '--config', str(s / 'acceptance.json')], text=True, capture_output=True, timeout=1500)
    finally:
        cleared = fault(s, 'clear')
    if r.returncode == 0 or WIPE_FAILED not in r.stderr:
        die('the release did not stop with WipeFailed: exit %d: %s' % (r.returncode, (r.stderr or r.stdout).strip()[-300:]))
    if cleared:
        die('the lab BMC fault was not lifted: %s' % cleared)
    held_spec = custody(s)['spec']
    now = held(held_spec)
    if now['type'] != 'Release' or now['allocation'] != allocation or 'Cleaning' not in now['openGates'] or now['recovery'] or now['activeOperation']:
        die('custody does not hold the stopped release: %s' % now)
    m = provider(s, 'get', 'machineallocation', allocation)
    cleaning = condition(m, 'Cleaning')
    if m['status'].get('phase') != 'Releasing' or not cleaning or cleaning['status'] != 'False' or cleaning['reason'] != 'WipeFailed':
        die('the allocation did not stop Releasing with WipeFailed: %s, %s' % (m['status'].get('phase'), cleaning))
    wipes = sorted(scenarios.wipes_for(s, allocation), key=lambda w: w['spec']['step'])
    names = [w['metadata']['name'] for w in wipes]
    if names != ['%s-wipe-%d' % (allocation, n) for n in range(1, MAX_WIPE_STEPS + 1)]:
        die('expected the release\'s %d wipe steps, got %s' % (MAX_WIPE_STEPS, names))
    if any(w['status'].get('phase') != 'Failed' or w['spec'].get('recovery') for w in wipes):
        die('a release wipe did not end Failed: %s' % [(w['metadata']['name'], w['status'].get('phase'), w['status'].get('reason')) for w in wipes])
    # Refused before any effect: the BMC got no effect, and the site journaled
    # no step of any of them.
    effects = rf.mutating(rf.audit(s)[mark:])
    if effects:
        die('a refused wipe reached the BMC: %s' % [{k: e.get(k) for k in ('method', 'path', 'resetType')} for e in effects])
    keys = {harness.operation_key('DeviceWipe', w['metadata']['name'], w['status'].get('fence', 0)) for w in wipes}
    journaled = [o['operation'] for o in harness.journal(s) or [] if o['operation'] in keys]
    if journaled:
        die('the site journaled a refused wipe: %s' % journaled)
    status = scenarios.wait_for(lambda: (lambda st: st if 'WipeFailed' in reasons(st) else None)(summary(s)), 120, 'ServerStatus to report the release stopped')
    if status.get('stage') != 'Releasing' or status.get('health') != 'NeedsAction':
        die('ServerStatus does not report the server stranded: %s' % {k: status.get(k) for k in ('stage', 'health', 'reasons', 'next')})
    record = {'allocation': allocation, 'fault': {'armed': armed, 'cleared': cleared, 'how': 'the lab BMC hid ResetType On, so the site refused each wipe before any effect'},
              'release': {'exitCode': r.returncode, 'error': 'ErrWipeFailed', 'phase': 'Releasing', 'cleaning': {k: cleaning[k] for k in ('status', 'reason')}},
              'wipes': [{'name': w['metadata']['name'], 'step': w['spec']['step'], 'phase': w['status']['phase'], 'reason': w['status'].get('reason'),
                         'fence': w['status'].get('fence')} for w in wipes],
              'bmcEffects': 0, 'journaledSteps': 0, 'custody': now,
              'serverStatus': {k: status.get(k) for k in ('stage', 'health', 'next')} | {'reasons': reasons(status)}}
    rf.write(s / 'redfish' / 'recovery.json', {'allocation': allocation, 'fence': now['fence']})
    scenarios.write(s, 'release-strand.json', record)
    print('release-strand: consumer-b\'s %d release wipes were refused before any BMC effect and the release stopped WipeFailed at fence %d; ServerStatus reports the server stranded'
          % (len(wipes), now['fence']))


def machine_allocation(s, project):
    """The one MachineAllocation for a consumer's current Machine."""
    m = scenarios.get(s, project + '/management-project.json', '-n', 'default', 'get', 'machine', 'allocation')
    allocations = [a for a in scenarios.items(s, 'machineallocations') if a['metadata'].get('labels', {}).get('fleet.datumapis.com/machine-uid') == m['metadata']['uid']]
    if len(allocations) != 1:
        die('expected one MachineAllocation for %s\'s Machine, found %d' % (project, len(allocations)))
    return allocations[0]


def released(s):
    """Consumer A's ordinary release: one release wipe, its first step,
    Succeeded; the disk is all zeroes now, not only at the end of the run."""
    allocation = machine_allocation(s, 'consumer-a')
    name = allocation['metadata']['name']
    if allocation['status'].get('phase') != 'Released' or condition(allocation, 'Recovered'):
        die('consumer A\'s allocation is %s with conditions %s' % (allocation['status'].get('phase'), [c['type'] for c in allocation['status'].get('conditions', [])]))
    wipes = sorted(scenarios.wipes_for(s, name), key=lambda w: w['spec']['step'])
    if [w['metadata']['name'] for w in wipes] != [name + '-wipe-1'] or wipes[0]['status'].get('phase') != 'Succeeded' or wipes[0]['spec'].get('recovery'):
        die('expected the release\'s own first wipe to succeed, got %s' % [(w['metadata']['name'], w['status'].get('phase'), bool(w['spec'].get('recovery'))) for w in wipes])
    if wipes[0]['spec']['creator']['username'] != whoami(s, 'provider/release-project.json'):
        die('the release wipe is not the release controller\'s')
    if scenarios.items(s, 'devicereleaserecoveries'):
        die('a recovery exists after the ordinary release')
    spec = custody(s)['spec']
    if spec['holder']['type'] != 'None' or spec.get('activeOperation'):
        die('custody did not return the server after the release: %s' % held(spec))
    wiped, zero = rf.disk_sha(s, rf.TARGET_A['disk']), rf.zero_sha()
    if wiped != zero:
        die('target A\'s disk is not all zeroes after consumer A\'s release')
    b = rf.target_b_untouched(s, rf.audit(s))
    scenarios.write(s, 'release-wiped.json', {'allocation': name, 'phase': 'Released', 'wipe': {'name': wipes[0]['metadata']['name'], 'step': 1, 'phase': 'Succeeded',
                                                                                                 'fence': wipes[0]['status'].get('fence'), 'recovery': None},
                                              'custody': held(spec), 'targetA': {'diskSHA256': wiped, 'zeroDiskSHA256': zero}, 'targetB': b})
    print('release-wiped: consumer-a\'s release wiped target A with its own first wipe %s, which Succeeded; the disk hashes as all zeroes, custody is free and target B untouched'
          % wipes[0]['metadata']['name'])


def machine(s):
    """Consumer B creates a new Machine for a later cycle of the released
    server, under the same name: a new incarnation, so a new allocation."""
    r = scenarios.kubectl(s, 'consumer-b/management-project.json', '-n', 'default', 'get', 'machine', 'allocation', check=False)
    if r.returncode == 0 or 'NotFound' not in r.stderr:
        die('consumer B\'s released Machine remains')
    spec = custody(s)['spec']
    if spec['holder']['type'] != 'None' or spec.get('activeOperation') or scenarios.items(s, 'devicereleaserecoveries'):
        die('the server is not free for a later cycle: %s' % held(spec))
    scenarios.kubectl(s, 'consumer-b/customer-project.json', '-n', 'default', 'create', '-f', '-', input=json.dumps(MACHINE))
    created = scenarios.wait_for(lambda: (lambda r: json.loads(r.stdout) if r.returncode == 0 else None)(
        scenarios.kubectl(s, 'consumer-b/management-project.json', '-n', 'default', 'get', 'machine', 'allocation', '-o', 'json', check=False)), 60, 'the new Machine')
    if created['metadata'].get('finalizers') or created.get('status'):
        die('the new Machine already has finalizers or status')
    print('recycle-machine: consumer-b created a new Machine for a later cycle of the released server')


def whoami(s, config):
    """The username a credential authenticates as."""
    r = scenarios.kubectl(s, config, 'auth', 'whoami', '-o', 'json')
    return json.loads(r.stdout)['status']['userInfo']['username']


def create(s, name, allocation, fence, reason):
    """Create a recovery as the recovery operator, with the device-uid and
    allocation-uid labels and custody's holder and the given fence."""
    device = provider(s, 'get', 'device', DEVICE)
    held_by = provider(s, 'get', 'machineallocation', allocation)
    body = {'apiVersion': 'fleet.datumapis.com/v1alpha1', 'kind': 'DeviceReleaseRecovery',
            'metadata': {'name': name, 'namespace': NS, 'labels': {'fleet.datumapis.com/device-uid': device['metadata']['uid'],
                                                                  'fleet.datumapis.com/allocation-uid': held_by['metadata']['uid']}},
            'spec': {'creator': {'username': whoami(s, OPERATOR)}, 'deviceRef': {'name': DEVICE}, 'authority': {'serviceRequest': {'reason': reason}},
                     'expectedSystemUUID': device['spec']['identity']['systemUUID'], 'allocationRef': {'name': allocation},
                     'expectedHolder': custody(s)['spec']['holder']['type'], 'expectedFence': fence}}
    scenarios.kubectl(s, OPERATOR, 'create', '-f', '-', input=json.dumps(body))
    return body


def ended(s, name, timeout):
    def done():
        st = recovery(s, name).get('status') or {}
        return st if st.get('phase') in ('Succeeded', 'Failed', 'Cancelled') else None
    return scenarios.wait_for(done, timeout, 'recovery %s to end' % name)


def stale(s):
    allocation, fence = recorded(s)['allocation'], recorded(s)['fence']
    before = custody(s)['spec']
    if held(before)['fence'] != fence:
        die('custody moved since the release stopped: %s' % held(before))
    wipes = sorted(w['metadata']['name'] for w in scenarios.items(s, 'devicewipes'))
    mark = len(rf.audit(s))
    body = create(s, STALE, allocation, fence - 1, 'acceptance: a recovery read before the release stopped')
    status = ended(s, STALE, 180)
    if status['phase'] != 'Failed' or status.get('reason') != 'HolderChanged' or status.get('acceptance') or status.get('wipes'):
        die('the stale recovery was not refused with HolderChanged: %s' % {k: status.get(k) for k in ('phase', 'reason', 'acceptance', 'wipes')})
    after = custody(s)['spec']
    if after != before:
        die('custody changed for a stale recovery: %s, then %s' % (held(before), held(after)))
    if own_wipes(s, STALE) or sorted(w['metadata']['name'] for w in scenarios.items(s, 'devicewipes')) != wipes:
        die('a wipe was created for the stale recovery')
    effects = rf.mutating(rf.audit(s)[mark:])
    if effects:
        die('the BMC received an effect for the stale recovery: %s' % [{k: e.get(k) for k in ('method', 'path', 'resetType')} for e in effects])
    if recovery(s, STALE)['metadata'].get('finalizers'):
        die('the refused recovery holds a finalizer')
    summary_ = scenarios.wait_for(lambda: (lambda st: st if 'RecoveryFailed' in reasons(st) else None)(summary(s)), 120, 'ServerStatus to report the failed recovery')
    scenarios.write(s, 'release-recovery-stale.json', {'recovery': STALE, 'creator': body['spec']['creator']['username'], 'expectedFence': fence - 1, 'custodyFence': fence,
                                                       'phase': status['phase'], 'reason': status['reason'], 'acceptance': None, 'wipes': 0, 'bmcEffects': 0,
                                                       'custodyUnchanged': True, 'serverStatusReasons': reasons(summary_)})
    print('release-recovery-stale: a recovery expecting fence %d, below custody\'s %d, was refused with HolderChanged; custody unchanged, no wipe, no BMC effect' % (fence - 1, fence))


def recover(s):
    allocation, fence = recorded(s)['allocation'], recorded(s)['fence']
    if held(custody(s)['spec'])['fence'] != fence:
        die('custody moved since the release stopped')
    release_wipes = sorted(w['metadata']['name'] for w in scenarios.wipes_for(s, allocation) if not w['spec'].get('recovery'))
    entries = rf.audit(s)
    mark, starts = len(entries), rf.qemu_starts(s, rf.TARGET_A['domain'])
    installed = rf.disk_sha(s, rf.TARGET_A['disk'])
    zero = rf.zero_sha()
    if installed == zero:
        die('target A\'s disk is all zeroes before the recovery: the later cycle installed nothing')
    body = create(s, RECOVERY, allocation, fence, 'acceptance: every release wipe of the server failed')
    status = ended(s, RECOVERY, 2100)
    if status['phase'] != 'Succeeded' or status.get('reason') != 'Released':
        die('the recovery ended %s: %s: %s' % (status['phase'], status.get('reason'), status.get('message', '')[:200]))
    accepted = status.get('acceptance') or {}
    if accepted.get('states') != ['WipeFailed'] or accepted.get('holder') != 'Release' or accepted.get('fence') != fence or accepted.get('allocationPhase') != 'Releasing':
        die('the recovery accepted %s' % {k: accepted.get(k) for k in ('states', 'holder', 'fence', 'allocationPhase')})
    # Its own wipes, by the release controller, each with spec.recovery: at
    # most three, the last of which succeeded.
    wipes = own_wipes(s, RECOVERY)
    names = [w['metadata']['name'] for w in wipes]
    if not 1 <= len(wipes) <= MAX_WIPE_STEPS or names != ['%s-wipe-%d' % (RECOVERY, n) for n in range(1, len(wipes) + 1)] or [w['name'] for w in status.get('wipes', [])] != names:
        die('expected one to %d recovery wipes named for the recovery, got %s, status %s' % (MAX_WIPE_STEPS, names, status.get('wipes')))
    release = whoami(s, 'provider/release-project.json')
    for w in wipes:
        if w['spec']['creator']['username'] != release or (w['spec']['authority'].get('allocationRef') or {}).get('name') != allocation:
            die('recovery wipe %s is not the release controller\'s for allocation %s' % (w['metadata']['name'], allocation))
    if wipes[-1]['status'].get('phase') != 'Succeeded':
        die('the recovery\'s last wipe is %s' % wipes[-1]['status'].get('phase'))
    if sorted(w['metadata']['name'] for w in scenarios.wipes_for(s, allocation) if not w['spec'].get('recovery')) != release_wipes:
        die('the release made another wipe during the recovery')
    # The release finished: custody is free and the allocation Released, with
    # the condition that says staff took the server back.
    after = held(custody(s)['spec'])
    if after['type'] != 'None' or after['recovery'] or after['activeOperation'] or after['fence'] <= fence:
        die('custody did not return the server after the recovery: %s' % after)
    m = provider(s, 'get', 'machineallocation', allocation)
    recovered = condition(m, 'Recovered')
    if m['status'].get('phase') != 'Released' or not recovered or recovered['reason'] != 'StaffRecovery' or condition(m, 'Cleaning'):
        die('the allocation is not Released and Recovered: %s, %s' % (m['status'].get('phase'), [c['type'] for c in m['status'].get('conditions', [])]))
    scenarios.wait_for(lambda: not recovery(s, RECOVERY)['metadata'].get('finalizers'), 120, 'the recovery to drop its finalizer')
    # Target A: wiped, by one effective On per recovery wipe and no other
    # target's effect. Target B: as the baseline recorded it.
    entries = rf.audit(s)
    effects = rf.mutating(entries[mark:])
    ons = [e for e in effects if e.get('resetType') == 'On' and e.get('effect', '').startswith('started')]
    if len(ons) != len(wipes) or any(not e['path'].rstrip('/').startswith('/redfish/v1/Systems/' + rf.TARGET_A['system']) for e in effects):
        die('expected one effective On per recovery wipe, all to target A: %d On for %d wipes, effects %s' % (len(ons), len(wipes), [e['path'] for e in effects]))
    wiped = rf.disk_sha(s, rf.TARGET_A['disk'])
    if wiped != zero:
        die('target A\'s disk is not all zeroes after the recovery')
    b = rf.target_b_untouched(s, entries)
    status_after = scenarios.wait_for(lambda: (lambda st: st if st and not set(reasons(st)) & set(STRANDED) and st.get('heldBy', {}).get('type') != 'Release' else None)(summary(s)),
                                      120, 'ServerStatus to stop reporting the server stranded')
    scenarios.write(s, 'release-recovery.json', {
        'recovery': RECOVERY, 'creator': body['spec']['creator']['username'], 'labels': sorted(body['metadata']['labels']),
        'spec': {k: body['spec'][k] for k in ('deviceRef', 'allocationRef', 'expectedHolder', 'expectedFence')} | {'authority': 'serviceRequest'},
        'phase': status['phase'], 'reason': status['reason'], 'acceptance': {k: accepted.get(k) for k in ('states', 'holder', 'fence', 'allocationPhase')},
        'wipes': [{'name': w['metadata']['name'], 'step': w['spec']['step'], 'phase': w['status'].get('phase'), 'fence': w['status'].get('fence'), 'creator': 'release controller'} for w in wipes],
        'releaseWipes': release_wipes, 'custody': after, 'allocation': {'name': allocation, 'phase': 'Released', 'recovered': recovered['reason']},
        'targetA': {'diskSHA256Before': installed, 'diskSHA256After': wiped, 'zeroDiskSHA256': zero, 'onRequests': len(ons),
                    'qemuStarts': rf.qemu_starts(s, rf.TARGET_A['domain']) - starts},
        'targetB': b, 'serverStatus': {k: status_after.get(k) for k in ('stage', 'health')} | {'reasons': reasons(status_after), 'heldBy': status_after.get('heldBy', {}).get('type')}})
    print('release-recovery: recovery %s Succeeded with %d wipe%s of its own; target A\'s disk hashes as all zeroes; custody is free at fence %d and the allocation Released and Recovered; '
          'target B untouched' % (RECOVERY, len(wipes), '' if len(wipes) == 1 else 's', after['fence']))


if __name__ == '__main__':
    step, state = sys.argv[1], pathlib.Path(sys.argv[2])
    {'released': released, 'machine': machine, 'strand': strand, 'stale': stale, 'recover': recover}[step](state)
