#!/usr/bin/env python3
"""Offline checks that each https-install negative passes only for its own
cause: a Failed install with another negative's message, or with the right
message but the wrong evidence, must not pass. Never contacts a cluster."""
import contextlib
import inspect
import io
import json
import os
import pathlib
import sys
import subprocess
import tempfile
from unittest import mock

root = pathlib.Path(sys.argv[1]).resolve()
os.chdir(root)
sys.path.insert(0, str(root / 'hack/multiplane'))
import https_install_steps as steps  # noqa: E402
import https_install_disk as disk  # noqa: E402

failures = []


def check(name, condition):
    if not condition:
        failures.append(name)


RESTART = {'arms': 1, 'decoyUnchanged': True, 'overrideCleared': True, 'reportRequests': 0, 'postFaultTargetRoutes': ['other'],
           'targetWritten': True, 'debianRoot': True, 'reportFilesLeft': [], 'disarmed': True}


SENT_NOTHING = {'enrollments': [], 'resets': [], 'patches': 0, 'windowsOpened': 0, 'windowsLeftOpen': 0, 'poweredOn': True, 'rootEnrolled': False}


def good(label):
    reason, messages = steps.CAUSES[label]
    record = {'phase': 'Failed', 'reason': reason, 'message': messages[0]}
    if label == 'neg-secure-boot':
        record.update(SENT_NOTHING)
    if label == 'neg-firmware-trust':
        record.update(loaderRequests=0, admittedAt='2026-12-06T11:18:30Z', finishedAt='2026-12-06T11:39:40.123456789Z')
    if label == 'neg-site-restart':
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

check('neg-wrong-uuid rejects TargetUnsupported', steps.cause_problem('neg-wrong-uuid', dict(good('neg-wrong-uuid'), reason='TargetUnsupported')) is not None)
check('the worker no longer refuses a powered-on or unenrolled server', 'neg-already-on' not in steps.STEPS and 'neg-not-enrolled' not in steps.STEPS)


def effects(certificates, kinds):
    """BMC audit entries for the worker's certificate POSTs and resets."""
    base = '/redfish/v1/Systems/' + steps.SYSTEM
    return ([{'method': 'POST', 'path': base + '/Boot/Certificates', 'effect': e} for e in certificates]
            + [{'method': 'POST', 'path': base + '/Actions/ComputerSystem.Reset', 'resetType': k} for k in kinds])


PREPARED = steps.PREPARE_STEPS + ['install-power-on']
AMI = steps.ROOT_EFFECTS
check('a prepared install passes', steps.prepare_problems(PREPARED, effects(AMI, ['ForceOff', 'On', 'On'])) == [])
for name, evidence, certificates, kinds in (
        ('evidence without the enrollment', PREPARED[:1] + PREPARED[2:], AMI, ['ForceOff', 'On', 'On']),
        ('evidence without the power-off', PREPARED[:2] + PREPARED[3:], AMI, ['ForceOff', 'On', 'On']),
        ('evidence that prepares before the window', [PREPARED[1], PREPARED[2], PREPARED[0]] + PREPARED[3:], AMI, ['ForceOff', 'On', 'On']),
        ('evidence that does not name the owner GUID', [PREPARED[0], 'install-enroll-root'] + PREPARED[2:], AMI, ['ForceOff', 'On', 'On']),
        ('no enrollment', PREPARED, [], ['ForceOff', 'On', 'On']),
        ('an enrollment without the owner GUID retry', PREPARED, ['added'], ['ForceOff', 'On', 'On']),
        ('a root left enrolled', PREPARED, AMI[:2], ['ForceOff', 'On', 'On']),
        ('a second retry', PREPARED, AMI[:1] + AMI, ['ForceOff', 'On', 'On']),
        ('no power-off', PREPARED, AMI, ['On', 'On']),
        ('a power-off after power-on', PREPARED, AMI, ['On', 'ForceOff', 'On']),
        ('a second power-off', PREPARED, AMI, ['ForceOff', 'On', 'On', 'ForceOff'])):
    check('a prepared install rejects ' + name, steps.prepare_problems(evidence, effects(certificates, kinds)) != [])
check('neg-wrong-uuid rejects the unreadable UUID code',
      steps.cause_problem('neg-wrong-uuid', dict(good('neg-wrong-uuid'), message='the installer failed before writing the disk: system-uuid-unreadable')) is not None)

# neg-secure-boot is a refusal before the first write: any request to the
# server, a window, a server that is no longer running or a root that got
# enrolled must make it fail.
secure = good('neg-secure-boot')
for key, bad in (('enrollments', ['added']), ('enrollments', ['refused:owner-guid-missing']), ('resets', ['GracefulShutdown']), ('resets', ['ForceOff']),
                 ('patches', 1), ('windowsOpened', 1), ('windowsLeftOpen', 1), ('poweredOn', False), ('rootEnrolled', True)):
    check('neg-secure-boot rejects %s=%r' % (key, bad), steps.cause_problem('neg-secure-boot', dict(secure, **{key: bad})) is not None)
for key in SENT_NOTHING:
    check('neg-secure-boot rejects missing %s' % key, steps.cause_problem('neg-secure-boot', {k: v for k, v in secure.items() if k != key}) is not None)
check('neg-secure-boot rejects a message that names a change to the server',
      steps.cause_problem('neg-secure-boot', dict(secure, message=secure['message'] + '; the worker powered the server off before failing, and that is not undone')) is not None)
check('neg-secure-boot rejects another refusal', steps.cause_problem('neg-secure-boot', dict(secure, message='another boot override or HTTP boot URI is pending')) is not None)
trust = dict(good('neg-firmware-trust'), enrollments=[])
returned = dict(trust, resets=['On', 'ForceOff'], message=trust['message'] + '; ' + steps.POWER_RETURN)
check('neg-firmware-trust takes the power-off after an empty fetch window', steps.power_problem('neg-firmware-trust', returned, True) is None)
check('neg-firmware-trust takes a clause after the worker\'s note',
      steps.power_problem('neg-firmware-trust', dict(returned, message=returned['message'] + ': the fetch window ended'), True) is None)
check('the worker\'s power-return note is the one the Go worker writes',
      '"%s"' % steps.POWER_RETURN in (root / 'internal/site/redfishwork/httpsinstall.go').read_text())
for name, bad in (('a power-off before the power-on', dict(returned, resets=['ForceOff', 'On', 'ForceOff'])),
                  ('an enrollment', dict(returned, enrollments=['added:owner-guid'])),
                  ('no power-off after the power-on', dict(returned, resets=['On'])),
                  ('a power-off without the worker\'s note', dict(returned, message=trust['message'])),
                  ('a second power-on', dict(returned, resets=['On', 'ForceOff', 'On']))):
    check('neg-firmware-trust rejects ' + name, steps.power_problem('neg-firmware-trust', bad, True) is not None)
uuid = dict(good('neg-wrong-uuid'), enrollments=[], resets=['On'])
check('neg-wrong-uuid takes one power-on', steps.power_problem('neg-wrong-uuid', uuid, False) is None)
check('neg-wrong-uuid rejects a power-off after the power-on', steps.power_problem('neg-wrong-uuid', dict(uuid, resets=['On', 'ForceOff']), False) is not None)
check('neg-wrong-uuid rejects the worker\'s power-return note',
      steps.power_problem('neg-wrong-uuid', dict(uuid, message=uuid['message'] + '; ' + steps.POWER_RETURN), False) is not None)
check('window events count opens and what stays open',
      steps.window_events(['x', '{"event":"window-opened","window":"a"}', '{"event":"window-opened","window":"b"}', '{"event":"window-closed","window":"a"}', '{"route":"loader","at":"y"}']) == (2, 1))
check('window events on a quiet log', steps.window_events(['boot: listening']) == (0, 0))
check('the positive evidence names the window before the worker\'s writes',
      steps.PREPARE_STEPS == ['install-window', 'install-enroll-root owner-guid', 'install-power-off', 'install-arm'])

trust = good('neg-firmware-trust')
check('neg-firmware-trust rejects a served loader', steps.cause_problem('neg-firmware-trust', dict(trust, loaderRequests=1)) is not None)
check('neg-firmware-trust rejects an unrecorded loader count', steps.cause_problem('neg-firmware-trust', {k: v for k, v in trust.items() if k != 'loaderRequests'}) is not None)
check('neg-firmware-trust rejects a failure before the fetch window expired',
      steps.cause_problem('neg-firmware-trust', dict(trust, finishedAt='2026-12-06T11:30:00Z')) is not None)
check('neg-firmware-trust rejects a failure long after the fetch window expired',
      steps.cause_problem('neg-firmware-trust', dict(trust, finishedAt='2026-12-06T12:10:00Z')) is not None)
check('neg-firmware-trust rejects missing times', steps.cause_problem('neg-firmware-trust', dict(trust, finishedAt=None)) is not None)

for label in ('neg-site-restart',):
    for key, bad in (('arms', 2), ('decoyUnchanged', False), ('overrideCleared', False), ('reportRequests', 1),
                     ('targetWritten', False), ('debianRoot', False), ('reportFilesLeft', None),
                     ('reportFilesLeft', [steps.REPORT_FILES[0]]), ('postFaultTargetRoutes', []),
                     ('postFaultTargetRoutes', ['other', 'other']), ('postFaultTargetRoutes', ['other', 'report'])):
        check('%s rejects %s=%r' % (label, key, bad), steps.cause_problem(label, dict(good(label), **{key: bad})) is not None)
    check('%s rejects a written target without a disarm' % label, steps.cause_problem(label, dict(good(label), disarmed=False)) is not None)
    check('%s rejects an unwritten target without a disarm' % label,
          steps.cause_problem(label, dict(good(label), targetWritten=False, disarmed=False)) is not None)
    for key in RESTART:
        check('%s rejects missing %s' % (label, key),
              steps.cause_problem(label, {k: v for k, v in good(label).items() if k != key}) is not None)

ACROSS = {'phase': 'Succeeded', 'reason': None, 'message': None, 'firstBoot': {'rootDiskSerial': steps.TARGET['diskSerial'], 'imageDigest': 'sha256:' + 'a' * 64},
          'faultAt': '2026-12-06T11:19:30Z', 'admittedAt': '2026-12-06T11:18:30Z', 'endpointStarts': 1, 'arms': 1, 'windowsOpened': 1, 'windowsLeftOpen': 0, 'windowRecords': 0,
          'decoyUnchanged': True, 'overrideCleared': True, 'targetWritten': True, 'postFaultTargetRoutes': ['install-status', 'report']}
check('an install across an endpoint restart verifies', steps.restart_problem(ACROSS, 'sha256:' + 'a' * 64) is None)
check('an install across an endpoint restart verifies with requests the new process answered 503', steps.restart_problem(dict(ACROSS, postFaultTargetRoutes=['other', 'install-status', 'report', 'report']), None) is None)
for key, bad in (('phase', 'Failed'), ('endpointStarts', 0), ('endpointStarts', 2), ('arms', 2), ('windowsOpened', 2), ('windowsLeftOpen', 1), ('windowRecords', 1), ('windowRecords', None),
                 ('decoyUnchanged', False), ('overrideCleared', False), ('targetWritten', False), ('faultAt', None), ('postFaultTargetRoutes', []),
                 ('postFaultTargetRoutes', ['install-status']), ('postFaultTargetRoutes', ['report']), ('firstBoot', {}),
                 ('firstBoot', {'rootDiskSerial': 'another', 'imageDigest': 'sha256:' + 'a' * 64})):
    check('an install across an endpoint restart rejects %s=%r' % (key, bad), steps.restart_problem(dict(ACROSS, **{key: bad}), 'sha256:' + 'a' * 64) is not None)
check('an install across an endpoint restart rejects another image', steps.restart_problem(ACROSS, 'sha256:' + 'b' * 64) is not None)
for key in ('endpointStarts', 'arms', 'windowsOpened', 'windowsLeftOpen', 'windowRecords', 'decoyUnchanged', 'overrideCleared', 'targetWritten', 'postFaultTargetRoutes'):
    check('an install across an endpoint restart rejects missing %s' % key, steps.restart_problem({k: v for k, v in ACROSS.items() if k != key}, None) is not None)
check('the lost-window message is no negative\'s cause', not any('restarted or lost' in m for _, messages in steps.CAUSES.values() for m in messages))

check('routes skips non-JSON lines and events',
      steps.routes(['boot: listening', '{"route": "loader", "at": "x"}', '{"event": "window-opened"}', '{"route": "report", "at": "y"}', '[1]']) == ['loader', 'report'])


fault = '2026-12-06T12:00:00Z'
log = [
    '{"route":"install-status","source":"%s","at":"2026-12-06T11:59:59Z"}' % steps.TARGET['ip'],
    '{"route":"other","source":"%s","at":"2026-12-06T12:03:00Z"}' % steps.TARGET['ip'],
    '{"route":"other","source":"192.0.2.99","at":"2026-12-06T12:04:00Z"}',
]
pinned = '{"event":"window-pinned","window":"0123456789abcdef","source":"%s"}'
opened = '{"event":"window-opened","window":"0123456789abcdef"}'
delivery = '{"seq":1,"at":"2026-12-06T12:00:00Z","route":"%s","source":"%s","bytes":1,"complete":%s}'
target, runtime = steps.TARGET['ip'], steps.BRIDGE
fetched = delivery % ('window-loader', target, 'true')
check('a window pinned to target A through its loader URL passes',
      steps.pin_problem(['boot: listening', opened, pinned % target, fetched, delivery % ('next', target, 'true')]) is None)
check('a firmware retry of the loader URL passes', steps.pin_problem([opened, pinned % target, fetched, fetched]) is None)
check('no pinned window is a problem', steps.pin_problem([opened, fetched]) is not None)
check('a window pinned elsewhere is a problem', steps.pin_problem([pinned % target, fetched, pinned % '192.0.2.99', delivery % ('window-loader', '192.0.2.99', 'true')]) is not None)
check('a pin with no window loader delivery is a problem', steps.pin_problem([opened, pinned % target, delivery % ('next', target, 'true')]) is not None)
check('a pin with only the public loader is a problem', steps.pin_problem([opened, pinned % target, delivery % ('loader', target, 'true')]) is not None)
check('a pin with only a HEAD of the loader URL is a problem', steps.pin_problem([opened, pinned % target, delivery % ('window-loader-head', target, 'true')]) is not None)
check('a pin with an incomplete window loader is a problem', steps.pin_problem([opened, pinned % target, delivery % ('window-loader', target, 'false')]) is not None)
check('a window loader served to another source proves no pin', steps.pin_problem([opened, pinned % target, delivery % ('window-loader', '192.0.2.99', 'true')]) is not None)
check('a window loader before the pin proves no pin', steps.pin_problem([opened, fetched, pinned % target]) is not None)
check('one window loader does not prove two pins', steps.pin_problem([pinned % target, fetched, pinned % target]) is not None)
check('a next script served before any pin is a problem', steps.pin_problem([opened, delivery % ('next', target, 'true'), pinned % target, fetched]) is not None)
check('the window loader routes count as loader requests', {'window-loader', 'window-loader-head', 'loader', 'loader-head'} <= set(steps.LOADER_ROUTES))

probe = delivery % ('other', runtime, 'false')
probed = [probe, opened, probe, pinned % target, fetched, probe]
check('probes answered 404, one while the window was unpinned, pass', steps.probe_problem(['404', '404', '404'], probed) is None)
check('no probe is a problem', steps.probe_problem([], probed) is not None and steps.probe_problem(None, probed) is not None)
check('a probe answered with the script is a problem', steps.probe_problem(['404', '200'], probed) is not None)
check('a probe that got no answer is a problem', steps.probe_problem(['404', 'curl exit 28'], probed) is not None)
check('a probe the endpoint served a next script is a problem',
      steps.probe_problem(['404'], [opened, probe, delivery % ('next', runtime, 'true'), pinned % target]) is not None)
check('the public loader fetched from the site runtime is not a probe answer',
      steps.probe_problem(['404'], [opened, probe, delivery % ('loader', runtime, 'true'), pinned % target]) is None)
check('a window route answered to the site runtime is a problem',
      steps.probe_problem(['404'], [opened, probe, delivery % ('window-loader', runtime, 'true'), pinned % target]) is not None)
check('probes only before the window opened prove nothing', steps.probe_problem(['404'], [probe, opened, pinned % target, fetched]) is not None)
check('probes only after the pin prove nothing', steps.probe_problem(['404'], [opened, pinned % target, fetched, probe]) is not None)
check('target A\'s own requests are not probes', steps.probe_problem(['404'], [opened, delivery % ('other', target, 'false'), pinned % target]) is not None)
check('the probe asks for target A\'s boot MAC over the lab root',
      steps.TARGET['mac'].replace(':', '-') == '52-54-00-77-01-0a' and steps.ENDPOINT_ROOT.endswith('/root.pem'))
check('post-fault routes isolate the target and time', steps.post_fault_target_routes(log, fault) == ['other'])
log.append('{"route":"other","source":"%s","at":"2026-12-06T12:05:00Z"}' % steps.TARGET['ip'])
check('a refused report remains visible as other', steps.post_fault_target_routes(log, fault) == ['other', 'other'])


def gpt(parts):
    """A protective MBR, a GPT header and 128-byte entries, as dd reads them."""
    table = bytearray(34 * 512)
    table[512:520] = b'EFI PART'
    table[512 + 72:512 + 80] = (2).to_bytes(8, 'little')
    table[512 + 80:512 + 84] = (128).to_bytes(4, 'little')
    table[512 + 84:512 + 88] = (128).to_bytes(4, 'little')
    for i, (first, last) in enumerate(parts):
        e = 1024 + i * 128
        table[e:e + 16] = b'\x01' * 16
        table[e + 32:e + 40] = first.to_bytes(8, 'little')
        table[e + 40:e + 48] = last.to_bytes(8, 'little')
    return bytes(table)


check('gpt reads each partition', steps.gpt_partitions(gpt([(262144, 4194270), (2048, 8191)])) == [(262144 * 512, 3932127 * 512), (2048 * 512, 6144 * 512)])
check('gpt on a blank disk is empty', steps.gpt_partitions(bytes(34 * 512)) == [])

# debugfs can exit zero on a lookup error. Only its exact missing-path
# diagnostic proves absence; failed reads must never count as a disarm.
path = steps.REPORT_FILES[0]
banner = 'debugfs 1.47.2 (1-Jan-2025)\n'
missing = path + ': File not found by ext2_lookup \n'
check('disk probe checks the same report files', disk.REPORT_FILES == steps.REPORT_FILES)
check('debugfs inode proves presence', disk.stat_present(subprocess.CompletedProcess([], 0, 'Inode: 12   Type: regular\n', banner), path) is True)
check('debugfs missing-path proves absence', disk.stat_present(subprocess.CompletedProcess([], 0, '', banner + missing), path) is False)
for name, result in (
        ('lookup I/O error', subprocess.CompletedProcess([], 0, '', banner + path + ': Input/output error while looking up inode\n')),
        ('no lookup output', subprocess.CompletedProcess([], 0, '', banner)),
        ('failed command', subprocess.CompletedProcess([], 1, '', banner + missing)),
        ('missing tool', subprocess.CompletedProcess([], 127, '', 'debugfs: not found')),
        ('filesystem not open', subprocess.CompletedProcess([], 0, '', banner + 'stat: Filesystem not open\n')),
        ('mixed error and absence', subprocess.CompletedProcess([], 0, '', banner + 'read failed\n' + missing)),
        ('inode with error', subprocess.CompletedProcess([], 0, 'Inode: 12   Type: regular\n', banner + 'read failed\n'))):
    try:
        disk.stat_present(result, path)
    except RuntimeError:
        pass
    else:
        failures.append('debugfs accepted ' + name)

# Exercise the partition reader with a readable Debian marker followed by
# a failed report lookup, the case that the old shell pipeline accepted.
with tempfile.TemporaryDirectory() as work:
    image = pathlib.Path(work) / 'disk'
    image.write_bytes(bytes(1080) + b'\x53\xef' + bytes(966))

    def probe_run(command, **kwargs):
        if command[0] == 'dd':
            destination = next(arg[3:] for arg in command if arg.startswith('of='))
            pathlib.Path(destination).write_bytes(image.read_bytes())
            return subprocess.CompletedProcess(command, 0, '', '')
        lookup = command[3][5:]
        if lookup == '/etc/debian_version':
            return subprocess.CompletedProcess(command, 0, 'Inode: 12   Type: regular\n', banner)
        return subprocess.CompletedProcess(command, 0, '', banner + lookup + ': Input/output error while looking up inode\n')

    with mock.patch.object(disk.subprocess, 'run', side_effect=probe_run):
        try:
            disk.report_files(str(image), 0, 2048)
        except RuntimeError:
            pass
        else:
            failures.append('partition reader accepted unreadable report files as absent')
    with mock.patch.object(disk.subprocess, 'run', side_effect=subprocess.CalledProcessError(1, ['dd'])):
        try:
            disk.report_files(str(image), 0, 2048)
        except subprocess.CalledProcessError:
            pass
        else:
            failures.append('partition reader accepted a failed copy')
    with mock.patch.object(disk.subprocess, 'run', side_effect=probe_run):
        try:
            disk.report_files(str(image), 0, 4096)
        except RuntimeError:
            pass
        else:
            failures.append('partition reader accepted a short copy')

# The seed every installation writes: the host named after a Device whose
# name is a hostname, no host for one whose name is not, the datasource file
# and the modes.
LONG_DEVICE = 'server-example-001.' + 'a' * 64


def seed(device, **change):
    meta = 'instance-id: fleet-0123456789abcdef\n'
    if steps.expected_hostname(device):
        meta += 'local-hostname: "%s"\n' % device
    out = {path: {'mode': mode} for path, mode in steps.SEED_MODES.items()}
    out[steps.SEED_DIR + '/meta-data']['data'] = meta
    out[steps.DATASOURCE]['data'] = steps.DATASOURCE_CONFIG
    for path, entry in change.items():
        out[path] = dict(out[path], **entry)
    return out


check('the disk probe and the steps read the same seed',
      disk.SEED_DIR == steps.SEED_DIR and disk.DATASOURCE == steps.DATASOURCE and set(disk.SEED_FILES) == set(steps.SEED_MODES)
      and set(disk.SEED_CONTENT) == {steps.SEED_DIR + '/meta-data', steps.DATASOURCE})
for device, want in ((steps.DEVICE, steps.DEVICE), ('server-example-001.rack-4', 'server-example-001.rack-4'),
                     ('a' * 63 + '.' + 'b' * 63, 'a' * 63 + '.' + 'b' * 63), ('a' * 64, None), (LONG_DEVICE, None),
                     ('Server-01', None), ('-server', None), ('server..01', None), ('', None)):
    check('the hostname for %r is %r' % (device, want), steps.expected_hostname(device) == want)
for device in (steps.DEVICE, LONG_DEVICE):
    check('the seed for %r passes' % device, steps.seed_problems(seed(device), device) == [])
check('the acceptance Device is a hostname', steps.expected_hostname(steps.DEVICE) == steps.DEVICE)
check('verify checks the target disk\'s seed against the Device', "seed_files(s, TARGET['uefiDisk'])" in inspect.getsource(steps.verify)
      and 'seed_problems(seed, DEVICE)' in inspect.getsource(steps.verify))
meta = steps.SEED_DIR + '/meta-data'
for name, device, bad in (
        ('no host for a Device that is a hostname', steps.DEVICE, seed(LONG_DEVICE)),
        ('a host for a Device that is not a hostname', LONG_DEVICE, seed(LONG_DEVICE, **{meta: {'data': 'instance-id: fleet-0123456789abcdef\nlocal-hostname: "%s"\n' % LONG_DEVICE}})),
        ('a truncated host for a Device that is not a hostname', LONG_DEVICE, seed(LONG_DEVICE, **{meta: {'data': 'instance-id: fleet-0123456789abcdef\nlocal-hostname: "server-example-001"\n'}})),
        ('another host', steps.DEVICE, seed(steps.DEVICE, **{meta: {'data': 'instance-id: fleet-0123456789abcdef\nlocal-hostname: "debian"\n'}})),
        ('an unquoted host', steps.DEVICE, seed(steps.DEVICE, **{meta: {'data': 'instance-id: fleet-0123456789abcdef\nlocal-hostname: %s\n' % steps.DEVICE}})),
        ('no instance-id', steps.DEVICE, seed(steps.DEVICE, **{meta: {'data': 'local-hostname: "%s"\n' % steps.DEVICE}})),
        ('empty meta-data', steps.DEVICE, seed(steps.DEVICE, **{meta: {'data': ''}})),
        ('user-data readable by all', steps.DEVICE, seed(steps.DEVICE, **{steps.SEED_DIR + '/user-data': {'mode': '0644'}})),
        ('a seed directory others can list', steps.DEVICE, seed(steps.DEVICE, **{steps.SEED_DIR: {'mode': '0755'}})),
        ('a meta-data mode that changed', steps.DEVICE, seed(steps.DEVICE, **{meta: {'mode': '0600'}})),
        ('a network-config mode that changed', steps.DEVICE, seed(steps.DEVICE, **{steps.SEED_DIR + '/network-config': {'mode': '0600'}})),
        ('a datasource file mode that changed', steps.DEVICE, seed(steps.DEVICE, **{steps.DATASOURCE: {'mode': '0600'}})),
        ('a datasource file with a network source', steps.DEVICE, seed(steps.DEVICE, **{steps.DATASOURCE: {'data': 'datasource_list:\n  - NoCloud\n  - Ec2\n'}})),
        ('no datasource file', steps.DEVICE, {k: v for k, v in seed(steps.DEVICE).items() if k != steps.DATASOURCE}),
        ('no Debian root', steps.DEVICE, None)):
    check('the seed check rejects ' + name, steps.seed_problems(bad, device) != [])

stat_ok = 'Inode: 12   Type: regular    Mode:  0600   Flags: 0x80000\n'
check('debugfs mode for a file', disk.stat_mode(subprocess.CompletedProcess([], 0, stat_ok, banner), path) == '0600')
check('debugfs mode for a directory',
      disk.stat_mode(subprocess.CompletedProcess([], 0, 'Inode: 13   Type: directory    Mode:  0700   Flags: 0x80000\n', banner), path) == '0700')
for name, result in (('a missing file', subprocess.CompletedProcess([], 0, '', banner + missing)),
                     ('no mode', subprocess.CompletedProcess([], 0, 'Inode: 12   Type: regular\n', banner)),
                     ('a lookup error', subprocess.CompletedProcess([], 0, '', banner + path + ': Input/output error while looking up inode\n'))):
    try:
        disk.stat_mode(result, path)
    except RuntimeError:
        pass
    else:
        failures.append('debugfs mode accepted ' + name)

with tempfile.TemporaryDirectory() as work:
    image = pathlib.Path(work) / 'disk'
    image.write_bytes(bytes(1080) + b'\x53\xef' + bytes(966))
    modes = {disk.SEED_DIR: '0700', disk.SEED_DIR + '/meta-data': '0644', disk.SEED_DIR + '/user-data': '0600',
             disk.SEED_DIR + '/network-config': '0644', disk.DATASOURCE: '0644'}

    def seed_run(cat_error=''):
        def run(command, **kwargs):
            if command[0] == 'dd':
                destination = next(arg[3:] for arg in command if arg.startswith('of='))
                pathlib.Path(destination).write_bytes(image.read_bytes())
                return subprocess.CompletedProcess(command, 0, '', '')
            verb, target = command[3].split(' ', 1)
            if verb == 'stat':
                mode = modes.get(target, '0644')
                return subprocess.CompletedProcess(command, 0, 'Inode: 12   Type: regular    Mode:  %s   Flags: 0x80000\n' % mode, banner)
            if target == disk.SEED_DIR + '/user-data':
                failures.append('the seed probe read user-data')
            return subprocess.CompletedProcess(command, 0, 'content of %s\n' % target, banner + cat_error)
        return run

    with mock.patch.object(disk.subprocess, 'run', side_effect=seed_run()):
        got = disk.seed_files(str(image), 0, 2048)
    check('the seed probe reads each mode', {k: v['mode'] for k, v in got.items()} == modes)
    check('the seed probe reads only meta-data and the datasource file',
          {k for k, v in got.items() if 'data' in v} == {disk.SEED_DIR + '/meta-data', disk.DATASOURCE})
    with mock.patch.object(disk.subprocess, 'run', side_effect=seed_run('read failed\n')):
        try:
            disk.seed_files(str(image), 0, 2048)
        except RuntimeError:
            pass
        else:
            failures.append('the seed probe accepted a failed read')

# The first boot, read from the disk: Fleet's datasource file sorts last,
# cloud-init ran from NoCloud with no error, and the hostname is the Device's.
BOOTED = {'cloudCfgD': ['01_debian_cloud.cfg', '05_logging.cfg', '90_dpkg.cfg', '99-fleet-datasource.cfg', 'README'], 'dsIdentifyCfg': False,
          'datasourceList': {}, 'hostname': steps.DEVICE, 'instanceID': 'fleet-0123456789abcdef',
          'result': {'datasource': 'DataSourceNoCloud [seed=/var/lib/cloud/seed/nocloud][dsmode=net]', 'errors': 0},
          'status': {'datasource': 'nocloud', 'stageErrors': {'init-local': 0, 'init': 0, 'modules-config': 0, 'modules-final': 0}, 'recoverableErrors': False}}
check('a first boot from the seed passes', steps.booted_problems(BOOTED, steps.DEVICE) == [])
check('a Device that is not a hostname keeps the image\'s hostname', steps.booted_problems(dict(BOOTED, hostname='debian'), LONG_DEVICE) == [])
for name, bad in (
        ('a config sorting after the datasource file', dict(BOOTED, cloudCfgD=BOOTED['cloudCfgD'] + ['99_zz.cfg'])),
        ('no datasource file', dict(BOOTED, cloudCfgD=['90_dpkg.cfg'])),
        ('no result yet', dict(BOOTED, result=None)),
        ('another datasource', dict(BOOTED, result={'datasource': 'DataSourceEc2Local', 'errors': 0})),
        ('cloud-init errors', dict(BOOTED, result=dict(BOOTED['result'], errors=1))),
        ('a stage error', dict(BOOTED, status=dict(BOOTED['status'], stageErrors=dict(BOOTED['status']['stageErrors'], init=1)))),
        ('no status', dict(BOOTED, status=None)),
        ('another instance-id', dict(BOOTED, instanceID='iid-datasource-none')),
        ('the image\'s hostname', dict(BOOTED, hostname='debian')),
        ('no Debian root', None)):
    check('the first-boot check rejects ' + name, steps.booted_problems(bad, steps.DEVICE) != [])
lines = steps.booted_lines(seed(steps.DEVICE), BOOTED)
check('verify prints the seed and the image\'s cloud.cfg.d', any(l.startswith('verify: seed: cloud.cfg.d ') and '90_dpkg.cfg' in l for l in lines)
      and any('local-hostname: "%s"' % steps.DEVICE in l for l in lines) and all(l.startswith('verify: ') for l in lines))
check('verify prints a state it could not read', len(steps.booted_lines(None, None)) == len(lines))
check('verify waits for the first boot and checks it', "booted_problems(booted, DEVICE)" in inspect.getsource(steps.verify)
      and "await_booted(s, TARGET['uefiDisk'])" in inspect.getsource(steps.verify))

with tempfile.TemporaryDirectory() as work:
    image = pathlib.Path(work) / 'disk'
    image.write_bytes(bytes(1080) + b'\x53\xef' + bytes(966))
    files = {'/etc/debian_version': '12\n', '/etc/cloud/cloud.cfg': 'datasource_list: [ NoCloud, None ]\n',
             '/etc/cloud/cloud.cfg.d/90_dpkg.cfg': '# dpkg\ndatasource_list: [ NoCloud, Ec2 ]\n',
             disk.DATASOURCE: 'datasource_list:\n  - NoCloud\n', '/etc/hostname': steps.DEVICE + '\n',
             '/var/lib/cloud/data/instance-id': 'fleet-0123456789abcdef\n',
             '/var/lib/cloud/data/result.json': '{"v1": {"datasource": "DataSourceNoCloud", "errors": ["secret text"]}}',
             '/var/lib/cloud/data/status.json': '{"v1": {"datasource": "nocloud", "init": {"errors": []}, "modules-final": {"errors": [], "recoverable_errors": {"WARNING": ["secret"]}}}}'}
    calls = []

    def booted_run(command, **kwargs):
        calls.append(command[0])
        if command[0] == 'dd':
            destination = next(arg[3:] for arg in command if arg.startswith('of='))
            pathlib.Path(destination).write_bytes(image.read_bytes())
            return subprocess.CompletedProcess(command, 0, '', '')
        if command[0] == 'e2fsck':
            return subprocess.CompletedProcess(command, 1, '', '')
        verb, target = command[3].split(' ', 1)
        if verb == 'ls':
            return subprocess.CompletedProcess(command, 0, '/2/040755/0/0/./1024/\n/2/040755/0/0/../1024/\n/20/100644/0/0/90_dpkg.cfg/40/\n'
                                               '/21/100644/0/0/99-fleet-datasource.cfg/30/\n/22/100644/0/0/README/9/\n', banner)
        if target not in files:
            return subprocess.CompletedProcess(command, 0, '', banner + target + ': File not found by ext2_lookup \n')
        if verb == 'stat':
            return subprocess.CompletedProcess(command, 0, 'Inode: 12   Type: regular    Mode:  0644   Flags: 0x80000\n', banner)
        return subprocess.CompletedProcess(command, 0, files[target], banner)

    with mock.patch.object(disk.subprocess, 'run', side_effect=booted_run):
        got = disk.booted_state(str(image), 0, 2048)
    check('the first-boot probe replays the journal before it reads', calls[:2] == ['dd', 'e2fsck'])
    check('the first-boot probe lists cloud.cfg.d', got['cloudCfgD'] == ['90_dpkg.cfg', '99-fleet-datasource.cfg', 'README'])
    check('the first-boot probe records which configs set datasource_list',
          got['datasourceList'] == {'/etc/cloud/cloud.cfg': ['datasource_list: [ NoCloud, None ]'],
                                    '/etc/cloud/cloud.cfg.d/90_dpkg.cfg': ['datasource_list: [ NoCloud, Ec2 ]'], disk.DATASOURCE: ['datasource_list:']})
    check('the first-boot probe reads the hostname and instance-id', got['hostname'] == steps.DEVICE and got['instanceID'] == 'fleet-0123456789abcdef')
    check('the first-boot probe counts errors without their text',
          got['result'] == {'datasource': 'DataSourceNoCloud', 'errors': 1} and 'secret' not in json.dumps(got))
    check('the first-boot probe reads stage errors and notes recoverable errors',
          got['status'] == {'datasource': 'nocloud', 'stageErrors': {'init': 0, 'modules-final': 0}, 'recoverableErrors': True})
    check('the first-boot probe notes no ds-identify.cfg', got['dsIdentifyCfg'] is False)
    del files['/var/lib/cloud/data/result.json']
    with mock.patch.object(disk.subprocess, 'run', side_effect=booted_run):
        check('the first-boot probe reports no result before the final stage', disk.booted_state(str(image), 0, 2048)['result'] is None)

    def failed_replay(command, **kwargs):
        if command[0] == 'e2fsck':
            return subprocess.CompletedProcess(command, 8, '', 'operational error')
        return booted_run(command, **kwargs)

    with mock.patch.object(disk.subprocess, 'run', side_effect=failed_replay):
        try:
            disk.booted_state(str(image), 0, 2048)
        except RuntimeError:
            pass
        else:
            failures.append('the first-boot probe read a copy whose journal it could not replay')

with tempfile.TemporaryDirectory() as work:
    state = pathlib.Path(work)
    (state / 'cell-admin.yaml').touch()
    (steps.lab(state) / 'inputs.json').write_text('{}')
    deployment = {'spec': {'template': {'spec': {'containers': [{
        'name': 'site', 'env': [{'name': 'FLEET_SITE_PROVIDER', 'value': 'hardware'}],
        'envFrom': [{'configMapRef': {'name': 'fleet-site-https-boot'}}],
    }]}}}}
    for tools_exit, probe_exit in ((0, 0), (1, 0), (0, 1)):
        def runtime_result(state, *command, **kwargs):
            code = tools_exit if command[0] == 'sh' else probe_exit if command[0] == 'python3' else 0
            return subprocess.CompletedProcess(command, code, '', '')

        with mock.patch.object(steps.rf, 'kubectl', return_value=subprocess.CompletedProcess([], 0, json.dumps(deployment), '')), \
                mock.patch.object(steps.rf, 'runtime', side_effect=runtime_result) as runtime, \
                mock.patch.object(steps.rf, 'bmc', return_value=subprocess.CompletedProcess([], 0, 'uefi\n', '')), \
                mock.patch.object(steps, 'provider', return_value=subprocess.CompletedProcess([], 0, 'yes\n', '')), \
                contextlib.redirect_stdout(io.StringIO()):
            exit_code = 0
            try:
                steps.preflight(state)
            except SystemExit as error:
                exit_code = error.code
        expected_exit = steps.NOT_RUNNABLE if tools_exit or probe_exit else 0
        check('preflight tools=%s probe=%s exit' % (tools_exit, probe_exit), exit_code == expected_exit)
        missing_tools = json.loads((steps.lab(state) / 'preflight.json').read_text())['missing']
        check('preflight records only the failed runtime check', len(missing_tools) == bool(expected_exit))
        runtime_calls = [call.args[1:] for call in runtime.call_args_list]
        check('preflight checks every disk-probe dependency',
              all('command -v ' + tool in runtime_calls[0][2] for tool in ('python3', 'debugfs', 'e2fsck', 'dd', 'mkfs.ext4', 'curl')))
        probe_calls = [command for command in runtime_calls if command[0] == 'python3']
        check('preflight skips probe only when a tool is missing', len(probe_calls) == (0 if tools_exit else 1))
        if probe_calls:
            check('preflight invokes the real self-test', probe_calls[0] == (
                'python3', '-c', (root / 'hack/multiplane/https_install_disk.py').read_text(), '--self-test'))

if failures:
    raise SystemExit('https-install negatives:\n  ' + '\n  '.join(failures))
print('https-install negatives: ok')
