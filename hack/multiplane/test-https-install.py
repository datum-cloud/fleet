#!/usr/bin/env python3
"""Offline checks that each https-install negative passes only for its own
cause: a Failed install with another negative's message, or with the right
message but the wrong evidence, must not pass. Never contacts a cluster."""
import os
import pathlib
import sys

root = pathlib.Path(sys.argv[1]).resolve()
os.chdir(root)
sys.path.insert(0, str(root / 'hack/multiplane'))
import https_install_steps as steps  # noqa: E402

failures = []


def check(name, condition):
    if not condition:
        failures.append(name)


RESTART = {'arms': 1, 'decoyUnchanged': True, 'overrideCleared': True, 'reportRequests': 0, 'windowClosed': True,
           'targetWritten': True, 'disarmed': True}


def good(label):
    reason, messages = steps.CAUSES[label]
    record = {'phase': 'Failed', 'reason': reason, 'message': messages[0]}
    if label == 'neg-firmware-trust':
        record.update(loaderRequests=0, admittedAt='2026-12-06T11:18:30Z', finishedAt='2026-12-06T11:39:40.123456789Z')
    if label in ('neg-site-restart', 'neg-endpoint-restart'):
        record.update(RESTART)
    return record


for label in steps.NEGATIVES:
    check('%s passes its own cause' % label, steps.cause_problem(label, good(label)) is None)
    suffixed = dict(good(label), message=good(label)['message'] + '; the install window could not be shown closed')
    check('%s passes with the undo suffix' % label, steps.cause_problem(label, suffixed) is None)
    check('%s rejects Succeeded' % label, steps.cause_problem(label, dict(good(label), phase='Succeeded')) is not None)
    check('%s rejects a missing message' % label, steps.cause_problem(label, dict(good(label), message=None)) is not None)
    for other in steps.NEGATIVES:
        if steps.CAUSES[other][1] == steps.CAUSES[label][1]:
            continue
        for message in steps.CAUSES[other][1]:
            check('%s rejects %s\'s message' % (label, other), steps.cause_problem(label, dict(good(label), message=message)) is not None)
    for message in ('the installer failed before writing the disk: image-download-failed',
                    'the boot endpoint is unreachable or failed TLS verification',
                    'the operation\'s deadline passed'):
        check('%s rejects %r' % (label, message), steps.cause_problem(label, dict(good(label), message=message)) is not None)

check('neg-already-on rejects StepFailed', steps.cause_problem('neg-already-on', dict(good('neg-already-on'), reason='StepFailed')) is not None)
check('neg-wrong-uuid rejects the unreadable UUID code',
      steps.cause_problem('neg-wrong-uuid', dict(good('neg-wrong-uuid'), message='the installer failed before writing the disk: system-uuid-unreadable')) is not None)

trust = good('neg-firmware-trust')
check('neg-firmware-trust rejects a served loader', steps.cause_problem('neg-firmware-trust', dict(trust, loaderRequests=1)) is not None)
check('neg-firmware-trust rejects an unrecorded loader count', steps.cause_problem('neg-firmware-trust', {k: v for k, v in trust.items() if k != 'loaderRequests'}) is not None)
check('neg-firmware-trust rejects a failure before the fetch window expired',
      steps.cause_problem('neg-firmware-trust', dict(trust, finishedAt='2026-12-06T11:30:00Z')) is not None)
check('neg-firmware-trust rejects a failure long after the fetch window expired',
      steps.cause_problem('neg-firmware-trust', dict(trust, finishedAt='2026-12-06T12:10:00Z')) is not None)
check('neg-firmware-trust rejects missing times', steps.cause_problem('neg-firmware-trust', dict(trust, finishedAt=None)) is not None)

for label in ('neg-site-restart', 'neg-endpoint-restart'):
    for key, bad in (('arms', 2), ('decoyUnchanged', False), ('overrideCleared', False), ('reportRequests', 1), ('windowClosed', False)):
        check('%s rejects %s=%r' % (label, key, bad), steps.cause_problem(label, dict(good(label), **{key: bad})) is not None)
    check('%s rejects a written target without a disarm' % label, steps.cause_problem(label, dict(good(label), disarmed=False)) is not None)
    check('%s passes an unwritten target without a disarm' % label,
          steps.cause_problem(label, dict(good(label), targetWritten=False, disarmed=False)) is None)

check('a disarm line matches', steps.DISARMED.search('[  250.1] fleet-install: disarm: removed the report token from the installed root') is not None)
check('a halt matches', steps.INSTALLER_SETTLED.search('fleet-install: the install stopped; halted') is not None)
check('routes skips non-JSON lines', steps.routes(['boot: listening', '{"route": "loader"}', '{"route": "report"}', '[1]']) == ['loader', 'report'])
check('mask hides long tokens', '<masked>' in steps.mask('GET /install/' + 'a' * 40))

if failures:
    raise SystemExit('https-install negatives:\n  ' + '\n  '.join(failures))
print('https-install negatives: ok')
