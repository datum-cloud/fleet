#!/usr/bin/env python3
"""Offline checks that the https-burnin suite passes only for what it claims:
a run that is not the image's own pass on target A must not verify, and each
negative passes only for its own cause, never for another's outcome, a
verdict it must not carry or a capacity it must not leave. Never contacts a
cluster."""
import copy
import os
import pathlib
import sys

root = pathlib.Path(sys.argv[1]).resolve()
os.chdir(root)
sys.path.insert(0, str(root / 'hack/multiplane'))
import https_burnin_steps as steps  # noqa: E402

failures = []


def check(name, condition):
    if not condition:
        failures.append(name)


DIGEST = 'sha256:' + 'a' * 64
CONFIG = {'burnInDigest': DIGEST}
TARGET = steps.TARGET


def passed():
    return {'phase': 'Succeeded', 'reason': None, 'message': None, 'result': 'Passed', 'steps': list(steps.STEPS),
            'burnIn': {'method': 'HTTPSBootBurnIn', 'workloadDigest': DIGEST, 'result': 'Passed', 'redfishOff': True, 'restored': True, 'sourceAddress': TARGET['ip'],
                       'startedAt': '2026-12-06T11:00:00Z', 'completedAt': '2026-12-06T11:01:02Z',
                       'report': {'systemUUID': TARGET['uuid'], 'sourceAddress': TARGET['ip'], 'cpus': 2, 'testedBytes': 1 << 30, 'passes': 3}},
            'patches': 2, 'arms': 1, 'resets': ['ForceOff', 'On'], 'enrollments': ['refused:owner-guid-missing', 'added:owner-guid'], 'disksUnchanged': True,
            'rootEnrolled': True, 'powerState': 'Off', 'overrideCleared': True, 'pins': [TARGET['ip']], 'windowsOpened': 1, 'windowsLeftOpen': 0, 'windowRecords': 0,
            'reports': [{'outcome': 'accepted', 'source': TARGET['ip']}]}


def changed(record, path, value):
    out = copy.deepcopy(record)
    at = out
    for key in path[:-1]:
        at = at[key]
    at[path[-1]] = value
    return out


check('a pass verifies', not steps.pass_problems(passed(), CONFIG) and not steps.prepare_problems(passed()))
for name, path, value in (
        ('a failed operation', ['phase'], 'Failed'), ('a failed result', ['result'], 'Failed'), ('a failed burn-in', ['burnIn', 'result'], 'Failed'),
        ('another method', ['burnIn', 'method'], ''), ('another image', ['burnIn', 'workloadDigest'], 'sha256:' + 'b' * 64),
        ('another server', ['burnIn', 'report', 'systemUUID'], '00000000-0000-4000-8000-00000000f1ee'),
        ('another source', ['burnIn', 'report', 'sourceAddress'], steps.BRIDGE), ('another boot source', ['burnIn', 'sourceAddress'], steps.BRIDGE),
        ('one CPU', ['burnIn', 'report', 'cpus'], 1), ('too little memory', ['burnIn', 'report', 'testedBytes'], steps.MIN_TESTED_BYTES - 1),
        ('no pass', ['burnIn', 'report', 'passes'], 0), ('a code', ['burnIn', 'report', 'code'], 'memory-mismatch'),
        ('a short run', ['burnIn', 'completedAt'], '2026-12-06T11:00:59Z'), ('no start', ['burnIn', 'startedAt'], None),
        ('a server not shown off', ['burnIn', 'redfishOff'], False), ('an override not restored', ['burnIn', 'restored'], False),
        ('a server left on', ['powerState'], 'On'), ('an override left armed', ['overrideCleared'], False), ('a changed disk', ['disksUnchanged'], False),
        ('a window pinned elsewhere', ['pins'], [steps.BRIDGE]), ('two windows', ['windowsOpened'], 2), ('an open window', ['windowsLeftOpen'], 1),
        ('a kept window record', ['windowRecords'], 1), ('an unread site store', ['windowRecords'], None),
        ('a report from elsewhere', ['reports'], [{'outcome': 'accepted', 'source': steps.BRIDGE}]),
        ('two accepted reports', ['reports'], [{'outcome': 'accepted', 'source': TARGET['ip']}] * 2), ('no report', ['reports'], []),
        ('two arms', ['arms'], 2), ('three boot PATCHes', ['patches'], 3)):
    check('a pass with %s does not verify' % name, bool(steps.pass_problems(changed(passed(), path, value), CONFIG)))
for name, path, value in (
        ('no enrollment step', ['steps'], [n for n in steps.STEPS if n != 'netburnin-enroll-root']), ('no final power off step', ['steps'], steps.STEPS[:-2] + steps.STEPS[-1:]),
        ('an enrollment by someone else', ['enrollments'], []), ('a second power on', ['resets'], ['ForceOff', 'On', 'On']),
        ('no power off', ['resets'], ['On']), ('no root enrolled', ['rootEnrolled'], False)):
    check('a pass with %s does not show the worker preparing the server' % name, bool(steps.prepare_problems(changed(passed(), path, value))))
check('a final forced power off still shows the worker preparing the server', not steps.prepare_problems(changed(passed(), ['resets'], ['ForceOff', 'On', 'ForceOff'])))

FAULTED = {'faultAt': '2026-12-06T11:00:30+00:00', 'statusesAtFault': ['started', 'running']}
ENDED_OFF = dict(steps.ENDED_OFF)


def good(label):
    want = steps.CAUSES[label]
    if want['phase'] == 'Failed':
        record = {'phase': 'Failed', 'reason': want['reason'], 'message': want['message'], 'result': None, 'burnIn': None}
    else:
        record = dict(passed(), resets=['On'], enrollments=[])
        if label == 'neg-forged-report':
            record['forged'] = {'status': '404', 'routes': ['other']}
    record.update(dict(want.get('state', ())))
    if want.get('faulted'):
        record.update(FAULTED)
    if 'faultAfterAdmission' in want:
        record.update(admittedAt='2026-12-06T11:00:00+00:00', faultAt='2026-12-06T11:02:15+00:00')
    if 'prepared' in want:
        record['prepared'] = dict(want['prepared'], message='text')
    return record


for label in steps.NEGATIVES:
    want = steps.CAUSES[label]
    check('%s passes its own cause' % label, steps.cause_problem(label, good(label), CONFIG) is None)
    for other in steps.NEGATIVES:
        if other != label:
            check('%s rejects %s\'s outcome' % (label, other), steps.cause_problem(label, good(other), CONFIG) is not None)
    if want['phase'] == 'Failed':
        suffixed = dict(good(label), message=want['message'] + '; the burn-in window was closed, the server was shown powered off')
        check('%s passes with the undo suffix' % label, steps.cause_problem(label, suffixed, CONFIG) is None)
        check('%s rejects Succeeded' % label, steps.cause_problem(label, dict(good(label), phase='Succeeded'), CONFIG) is not None)
        check('%s rejects a missing message' % label, steps.cause_problem(label, dict(good(label), message=None), CONFIG) is not None)
        check('%s rejects another reason' % label, steps.cause_problem(label, dict(good(label), reason='DeadlineExceeded'), CONFIG) is not None)
        # An unknown outcome and a refusal carry no verdict of any kind.
        check('%s rejects a Passed result' % label, steps.cause_problem(label, dict(good(label), result='Passed'), CONFIG) is not None)
        check('%s rejects a failed verdict' % label, steps.cause_problem(label, dict(good(label), burnIn={'result': 'Failed'}), CONFIG) is not None)
    for key, value in want.get('state', ()):
        wrong = {True: False, False: True, 'Off': 'On', 'On': 'Off'}.get(value, 7) if not isinstance(value, list) else ['ForceOff']
        check('%s rejects %s=%r' % (label, key, wrong), steps.cause_problem(label, dict(good(label), **{key: wrong}), CONFIG) is not None)
    if want.get('faulted'):
        check('%s rejects a fault before the image ran' % label, steps.cause_problem(label, dict(good(label), statusesAtFault=['started']), CONFIG) is not None)
        check('%s rejects a fault that never struck' % label, steps.cause_problem(label, dict(good(label), faultAt=None), CONFIG) is not None)
    if 'prepared' in want:
        flipped = {'status': 'False' if want['prepared']['status'] == 'True' else 'True', 'reason': 'Commissioned'}
        check('%s rejects the other capacity' % label, steps.cause_problem(label, dict(good(label), prepared=flipped), CONFIG) is not None)
        check('%s rejects an unread capacity' % label, steps.cause_problem(label, dict(good(label), prepared=None), CONFIG) is not None)

restart = good('neg-site-restart')
check('neg-site-restart rejects a restart inside the start window', steps.cause_problem('neg-site-restart', dict(restart, faultAt='2026-12-06T11:01:26+00:00'), CONFIG) is not None)
check('neg-site-restart rejects a restart with no admission time', steps.cause_problem('neg-site-restart', dict(restart, admittedAt=None), CONFIG) is not None)
wrong = good('neg-wrong-uuid')
check('neg-wrong-uuid rejects another refusal', steps.cause_problem('neg-wrong-uuid', dict(wrong, message='the burn-in image did not run the burn-in (disk-visible)'), CONFIG) is not None)
check('neg-wrong-uuid rejects a failed verdict for wrong-server',
      steps.cause_problem('neg-wrong-uuid', dict(passed(), phase='Succeeded', result='Failed', failedPhase='BurnIn'), CONFIG) is not None)
forged = good('neg-forged-report')
check('neg-forged-report rejects an accepted forgery', steps.cause_problem('neg-forged-report', changed(forged, ['forged', 'status'], '200'), CONFIG) is not None)
check('neg-forged-report rejects a forgery the endpoint took as a report', steps.cause_problem('neg-forged-report', changed(forged, ['forged', 'routes'], ['burnin-report']), CONFIG) is not None)
check('neg-forged-report rejects a forgery that never arrived', steps.cause_problem('neg-forged-report', changed(forged, ['forged', 'routes'], []), CONFIG) is not None)
check('neg-forged-report rejects a report recorded from the runtime',
      steps.cause_problem('neg-forged-report', changed(forged, ['reports'], forged['reports'] + [{'outcome': 'rejected-token', 'source': steps.BRIDGE}]), CONFIG) is not None)
check('neg-forged-report rejects a run that did not pass', steps.cause_problem('neg-forged-report', changed(forged, ['burnIn', 'result'], 'Failed'), CONFIG) is not None)

restarted = good('endpoint-restart')
check('endpoint-restart rejects a run that did not pass', steps.cause_problem('endpoint-restart', changed(restarted, ['burnIn', 'result'], 'Failed'), CONFIG) is not None)
check('endpoint-restart rejects a run that failed for a lost window',
      steps.cause_problem('endpoint-restart', dict(restarted, phase='Failed', reason='StepFailed', message="the boot endpoint no longer holds the burn-in window this operation opened; the burn-in's outcome is unknown"), CONFIG) is not None)
check('endpoint-restart rejects an endpoint that was not restarted', steps.cause_problem('endpoint-restart', dict(restarted, endpointStarts=0), CONFIG) is not None)
check('endpoint-restart rejects a window opened again', steps.cause_problem('endpoint-restart', dict(restarted, windowsOpened=2), CONFIG) is not None)
check('endpoint-restart rejects a report from the runtime',
      steps.cause_problem('endpoint-restart', changed(restarted, ['reports'], restarted['reports'] + [{'outcome': 'rejected-token', 'source': steps.BRIDGE}]), CONFIG) is not None)

# The suite's phases run every negative the steps know, and no other.
script = (root / 'hack/multiplane/acceptance-https-burnin.sh').read_text()
listed = [line for line in script.splitlines() if line.startswith('negatives=')]
check('the suite runs exactly the known negatives', len(listed) == 1 and listed[0].split(':-', 1)[1].rstrip('}').split() == list(steps.NEGATIVES))
check('every step the suite names exists', all(name in steps.STEP_FUNCS for name in ('bridge', 'preflight', 'plan', 'baseline', 'unprepared', 'burnin', 'verify', 'evidence') + steps.NEGATIVES))

if failures:
    print('https-burnin harness self-test FAILED:\n  - ' + '\n  - '.join(failures))
    sys.exit(1)
print('https-burnin harness self-test passed')
