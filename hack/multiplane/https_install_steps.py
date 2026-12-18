#!/usr/bin/env python3
"""HTTPS install acceptance steps (hack/multiplane/acceptance-https-install.sh).

A staff member creates one DeviceInstallation; it must reach Succeeded only
from the installed OS's first-boot report. Every observation goes through the
cell's API, the lab BMC's Redfish API and audit, the lab disks' digests and
the site store. Evidence records phases, reasons, step names, digests and
counts, never a token, capability, credential or request body.

  bridge             the lab network is up, so the endpoint can bind its address
  preflight          every piece the run needs is present, or exit 3 naming
                     each missing one; nothing is changed
  baseline           target A Off, override Disabled, decoy and target disks
                     hashed, audit marked
  unprepared         the baseline, then the server as a person would hand it
                     over: no boot root in Boot.Certificates, a BMC that
                     refuses a certificate without an AMI owner GUID, and
                     power On
  install            create one staff DeviceInstallation and wait for it to
                     end; record its phase, reason and evidence. Until the
                     endpoint pins the window, ask it for target A's next
                     script from the site runtime, a source that knows the
                     boot MAC and not the window's boot secret
  verify             Succeeded, firstBoot names the target disk, the decoy is
                     unchanged, the override is cleared, the window is closed
                     and the site store holds no window record. The installed
                     root's seed names the host after the Device, or names no
                     host when the Device's name is not a hostname; the
                     datasource file lists NoCloud only and sorts last in the
                     image's cloud.cfg.d; user-data is 0600 in a 0700 seed
                     directory. After the first boot, read from the disk:
                     cloud-init ran from NoCloud with this window's
                     instance-id, its stages ended with no error, and
                     /etc/hostname is the Device's name. The worker
                     enrolled the root itself, on its second request,
                     powered the server off itself, and its evidence says so,
                     and removed the root again once the boot was restored;
                     the endpoint, told no source address, pinned the window
                     to target A and only through the window's loader URL,
                     which carries the boot secret; every next-script request
                     from the site runtime got 404, at least one of them
                     while the window was open and unpinned
  Each negative must fail for its own cause, named by the worker's message
  (CAUSES), not only end Failed. Each starts from a server that is off and
  holds the root verify enrolled again after the positive install removed
  it, so none prepares anything.
  neg-firmware-trust the BMC lists the root but the firmware is not given it:
                     no loader served, Failed when the fetch window expires,
                     both disks unchanged
  neg-wrong-uuid     the guest's SMBIOS UUID differs: Failed with the
                     installer's system-uuid-mismatch, both disks unchanged
  neg-site-restart   the site container stopped once the installer posted
                     started: Failed with the outcome unknown, one arm
  In the restart negative nothing touches power until the target settles
  on its own; then the decoy must be unchanged, the override cleared, no
  report taken, and the target must be written with a readable Debian root
  that no longer holds the first-boot report's config or unit link.
  endpoint-restart   not a negative: the endpoint stopped and started once
                     the installer posted started. The new process loads
                     the window from the cell's API, takes the installer's
                     written status and the first-boot report, and the
                     install ends Succeeded with one arm, one window opened
                     and none left open

A report from another source carrying the right token (contract section 5)
is not run here: the lab's view of the site store never carries the report
token, by design, so no lab step can forge one. The endpoint's unit tests
own that case.

Written against the contract (docs/development/https-install-contract.md);
docs/operations/https-install.md says what ran.
"""
import base64
import datetime
import hashlib
import json
import os
import pathlib
import re
import ssl
import subprocess
import sys
import time

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
import harness  # noqa: E402
import redfish_steps as rf  # noqa: E402  (cell, BMC and runtime helpers)

PROVIDER_NS = 'fleet-provider'
DEVICE = 'synthetic-device-central-01'
SYSTEM = 'System-1'
TARGET = next(t for t in json.loads(pathlib.Path('hack/redfish-lab/targets.json').read_text()) if t['system'] == SYSTEM)
# The staff member milo.py enrolls for this mode: unconfigured, so the
# coordinator classes it as staff.
PROVIDER = 'provider/install-staff-project.json'
TERMINAL = ('Succeeded', 'Failed')
# Exit code for a run that cannot start because a piece is missing.
NOT_RUNNABLE = 3


def lab(s):
    d = s / 'https-install'
    d.mkdir(mode=0o700, exist_ok=True)
    return d


def config(s):
    """The run's inputs: the pinned image and the boot
    root, written by acceptance-https-install.sh."""
    return json.loads((lab(s) / 'inputs.json').read_text())


def provider(s, *args, check=True, input=None):
    r = subprocess.run(['kubectl', '--kubeconfig', str(s / PROVIDER), '--request-timeout=30s', '-n', PROVIDER_NS, *args],
                       text=True, capture_output=True, input=input, timeout=60)
    if check and r.returncode:
        rf.die('provider %s failed: %s' % (' '.join(args[:2]), r.stderr.strip()[-300:]))
    return r


def redfish(s, method, path, body=None, etag=None):
    """One Redfish request from inside the BMC container, with the lab
    credential it mounts. Returns (status, document, headers)."""
    script = ('import base64,json,ssl,sys,urllib.request\n'
              'u=open("/etc/fleet-bmc-credentials/username").read().strip();p=open("/etc/fleet-bmc-credentials/password").read().strip()\n'
              'm,path,body,etag=sys.argv[1],sys.argv[2],sys.argv[3],sys.argv[4]\n'
              'r=urllib.request.Request("https://127.0.0.1:8443"+path,method=m,data=body.encode() if body else None)\n'
              'r.add_header("Authorization","Basic "+base64.b64encode((u+":"+p).encode()).decode());r.add_header("Content-Type","application/json")\n'
              'r.add_header("User-Agent","fleet-https-install-acceptance")\n'
              'etag and r.add_header("If-Match",etag)\n'
              'c=ssl._create_unverified_context()\n'
              'try:\n o=urllib.request.urlopen(r,context=c,timeout=30);code,data,h=o.status,o.read(),dict(o.headers)\n'
              'except urllib.error.HTTPError as e:\n code,data,h=e.code,e.read(),dict(e.headers)\n'
              'print(json.dumps({"status":code,"body":data.decode() or "null","headers":h}))\n')
    r = rf.bmc(s, 'python3', '-c', script, method, path, json.dumps(body) if body is not None else '', etag or '')
    out = json.loads(r.stdout)
    return out['status'], json.loads(out['body']), out['headers']


def system(s):
    status, doc, _ = redfish(s, 'GET', '/redfish/v1/Systems/' + SYSTEM)
    if status != 200:
        rf.die('the lab BMC answered %d for %s' % (status, SYSTEM))
    return doc


def reset(s, kind):
    status, _, _ = redfish(s, 'POST', '/redfish/v1/Systems/%s/Actions/ComputerSystem.Reset' % SYSTEM, {'ResetType': kind})
    if status != 204:
        rf.die('Reset %s answered %d' % (kind, status))


def certificates(s):
    _, doc, _ = redfish(s, 'GET', '/redfish/v1/Systems/%s/Boot/Certificates' % SYSTEM)
    return [m['@odata.id'] for m in doc['Members']]


def disks(s):
    return {'target': rf.disk_sha(s, TARGET['uefiDisk']), 'decoy': rf.disk_sha(s, TARGET['decoyDisk'])}


def boot_mutations(entries):
    return [e for e in rf.mutating(entries, SYSTEM) if e['path'].rstrip('/') == '/redfish/v1/Systems/' + SYSTEM]


def resets(entries):
    return [e for e in rf.mutating(entries, SYSTEM) if e['path'].endswith('ComputerSystem.Reset')]


def bridge(s):
    """Read target A once through the BMC, which defines the lab network as
    any first read does, and wait for its bridge address, where the boot
    endpoint listens."""
    system(s)
    for _ in range(60):
        if rf.runtime(s, 'sh', '-c', 'ip -4 addr show dev fleetpxe0 | grep -q "inet 192.168.77.1/"', check=False).returncode == 0:
            print('bridge: the lab bridge holds 192.168.77.1')
            return
        time.sleep(5)
    rf.die('the lab bridge never came up with 192.168.77.1')


def preflight(s):
    """Each piece this run needs, checked without changing anything. A
    missing piece is reported by name and the run stops before it begins."""
    root = pathlib.Path.cwd()
    missing = []

    def need(ok, what):
        if not ok:
            missing.append(what)
    client = '\n'.join(p.read_text() for p in (root / 'internal/httpsboot').glob('*.go') if not p.name.endswith('_test.go'))
    need('func (c *EvidenceClient) OpenWindow(' in client, 'slice B: EvidenceClient window methods (internal/httpsboot)')
    need((root / 'cmd/fleet-boot-https').is_dir() and 'installer-dir' in ''.join(p.read_text() for p in (root / 'cmd/fleet-boot-https').glob('*.go')),
         'slice B: fleet-boot-https -installer-dir')
    need((root / 'cmd/fleet-install').is_dir(), 'slice C: cmd/fleet-install')
    need((root / 'build/installer').is_dir(), 'slice C: build/installer')
    inputs = lab(s) / 'inputs.json'
    need(inputs.exists(), 'inputs.json (pinned image URL and digest, boot root)')
    if (s / 'cell-admin.yaml').exists():
        deploy = rf.kubectl(s, '-n', rf.SITE, 'get', 'deploy', 'fleet-site', '-o', 'json', check=False)
        spec = json.loads(deploy.stdout) if deploy.returncode == 0 else {}
        containers = spec.get('spec', {}).get('template', {}).get('spec', {}).get('containers', [])
        sources = [e.get('configMapRef', {}).get('name') for c in containers for e in c.get('envFrom', [])]
        env = {e.get('name'): e.get('value') for c in containers if c.get('name') == 'site' for e in c.get('env', [])}
        need(env.get('FLEET_SITE_PROVIDER') == 'hardware', 'the cell site in hardware mode (config/multiplane overlay)')
        need('fleet-site-https-boot' in sources, 'the cell site taking its install settings from the fleet-site-https-boot ConfigMap')
        for kind, name in (('configmap', 'fleet-site-https-boot'), ('configmap', 'fleet-site-https-boot-root'), ('secret', 'fleet-site-https-boot-token')):
            need(rf.kubectl(s, '-n', rf.SITE, 'get', kind, name, check=False).returncode == 0, kind + ' ' + name + ' in the cell')
        code = rf.runtime(s, 'sh', '-c', 'command -v curl && command -v mkfs.ext4 && command -v python3 && command -v debugfs && command -v e2fsck && command -v dd', check=False).returncode
        need(code == 0, 'curl, mkfs.ext4, python3, debugfs, e2fsck and dd in the site runtime (hack/local-vm/Containerfile)')
        if code == 0:
            probe = pathlib.Path('hack/multiplane/https_install_disk.py').read_text()
            result = rf.runtime(s, 'python3', '-c', probe, '--self-test', check=False)
            need(result.returncode == 0, 'disk probe can read present and absent files on a synthetic ext4 root')
        firmware = rf.bmc(s, 'printenv', 'FLEET_LAB_FIRMWARE', check=False).stdout.strip()
        need(firmware == 'uefi', 'the lab BMC built and run with FLEET_LAB_FIRMWARE=uefi')
        code = rf.runtime(s, 'test', '-r', '/usr/share/OVMF/OVMF_CODE_4M.fd', check=False).returncode
        need(code == 0, 'OVMF_CODE_4M.fd in the site runtime (hack/local-vm/site-runtime)')
        for path in (TARGET['uefiDisk'], TARGET['decoyDisk']):
            need(rf.runtime(s, 'test', '-f', path, check=False).returncode == 0, 'lab disk ' + path + ' (hack/https-install-lab/prepare-disks.sh)')
        who = provider(s, 'auth', 'can-i', 'create', 'deviceinstallations', check=False).stdout.strip()
        need(who == 'yes', 'a provider identity that may create a staff DeviceInstallation')
    else:
        need(False, 'a running multiplane topology (cell-admin.yaml in the state directory)')
    rf.write(lab(s) / 'preflight.json', {'missing': missing})
    if missing:
        print('https-install: not runnable; missing:\n  - ' + '\n  - '.join(missing))
        sys.exit(NOT_RUNNABLE)
    print('https-install preflight: every piece is present')


def fault(s, *args):
    return rf.bmc(s, 'python3', '/opt/fleet-lab/fleet_lab_adapter.py', 'fault', *args)


def root_enrolled(s):
    want = hashlib.sha256(ssl.PEM_cert_to_DER_cert(config(s)['rootPEM'])).hexdigest()
    for member in certificates(s):
        _, doc, _ = redfish(s, 'GET', member)
        if hashlib.sha256(ssl.PEM_cert_to_DER_cert(doc['CertificateString'])).hexdigest() == want:
            return True
    return False


def baseline(s):
    doc = system(s)
    if doc['PowerState'] != 'Off':
        reset(s, 'ForceOff')
    boot = system(s)['Boot']
    if boot['BootSourceOverrideEnabled'] != 'Disabled':
        rf.die('target A has a pending boot override before the run')
    state = {'disks': disks(s), 'auditLength': len(rf.audit(s)), 'boot': {k: boot.get(k) for k in ('BootSourceOverrideEnabled', 'BootSourceOverrideTarget', 'HttpBootUri')}}
    rf.write(lab(s) / 'baseline.json', state)
    print('baseline: target A Off with no override; decoy %s…' % state['disks']['decoy'][:12])


def unprepared(s):
    """Leave target A as a server nobody prepared: no boot root enrolled, a
    BMC that takes a boot certificate only with an AMI owner GUID, and power
    on. The audit mark follows, so every effect after it is the worker's."""
    baseline(s)
    for member in certificates(s):
        status, _, _ = redfish(s, 'DELETE', member)
        if status not in (200, 204):
            rf.die('Boot.Certificates refused to remove %s: %d' % (member, status))
    if root_enrolled(s):
        rf.die('the boot root is still in Boot.Certificates')
    fault(s, 'require-owner-guid', SYSTEM)
    reset(s, 'On')
    if system(s)['PowerState'] != 'On':
        rf.die('target A is not powered on')
    path = lab(s) / 'baseline.json'
    state = json.loads(path.read_text())
    state['auditLength'] = len(rf.audit(s))
    rf.write(path, state)
    print('unprepared: target A On, no boot root enrolled, certificates need an owner GUID')


def staff_install(s, label):
    """Create one staff DeviceInstallation in the admitted shape and return
    its name."""
    c = config(s)
    who = json.loads(provider(s, 'auth', 'whoami', '-o', 'json').stdout)['status']['userInfo']['username']
    uid = json.loads(provider(s, 'get', 'device', DEVICE, '-o', 'json').stdout)['metadata']['uid']
    body = {'apiVersion': 'fleet.datumapis.com/v1alpha1', 'kind': 'DeviceInstallation',
            'metadata': {'generateName': DEVICE + '-install-', 'namespace': PROVIDER_NS, 'labels': {'fleet.datumapis.com/device-uid': uid}},
            'spec': {'creator': {'username': who}, 'deviceRef': {'name': DEVICE}, 'authority': {'serviceRequest': {'reason': 'https-install acceptance: ' + label}},
                     'image': {'name': 'example-os', 'digest': c['imageDigest'], 'firmwareModes': ['UEFI'],
                               'downloads': [{'name': 'os', 'reference': '%s@%s' % (c['imageURL'], c['imageDigest'])}]},
                     'bootInterface': c['bootInterface'], 'targetDisks': ['serial:' + TARGET['diskSerial']], 'delivery': {'method': 'NetworkBoot'}}}
    out = json.loads(provider(s, 'create', '-o', 'json', '-f', '-', input=json.dumps(body)).stdout)
    return out['metadata']['name']


def await_end(s, name, timeout):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        o = json.loads(provider(s, 'get', 'deviceinstallation', name, '-o', 'json').stdout)
        st = o.get('status', {})
        if st.get('phase') in TERMINAL:
            return o
        time.sleep(10)
    rf.die('%s did not end within %ds' % (name, timeout))


def summary(o):
    st = o.get('status', {})
    first = (st.get('evidence') or {}).get('firstBoot') or {}
    return {'name': o['metadata']['name'], 'phase': st.get('phase'), 'reason': st.get('reason'), 'message': st.get('message'),
            'admittedAt': st.get('admittedAt'), 'finishedAt': st.get('finishedAt'),
            'steps': [e.get('name') for e in (st.get('evidence') or {}).get('steps') or []],
            'firstBoot': {k: first.get(k) for k in ('systemUUID', 'rootDiskSerial', 'imageDigest', 'bootMode')}}


# The lab bridge address: where the endpoint listens, and the source address
# of a request made from the site runtime, which is never target A's.
BRIDGE = '192.168.77.1'
ENDPOINT_ROOT = '/var/lib/fleet-lab/boot-https/root.pem'
# How long the install step keeps asking for target A's next script while it
# waits for the endpoint to pin the window.
PROBE_SECONDS = 15 * 60


def probe_next(s):
    """Ask the endpoint for target A's next script from the site runtime, as
    a caller that knows the boot MAC and not the boot secret would. Returns
    the HTTP status, or the reason no status came back."""
    r = rf.runtime(s, 'curl', '-sS', '-o', '/dev/null', '--max-time', '10', '--cacert', ENDPOINT_ROOT, '-w', '%{http_code}',
                   'https://%s/boot/v1/next/%s' % (BRIDGE, TARGET['mac'].replace(':', '-')), check=False)
    return r.stdout.strip() if r.returncode == 0 else 'curl exit %d' % r.returncode


def events(lines):
    out = []
    for line in lines:
        try:
            e = json.loads(line)
        except ValueError:
            continue
        if isinstance(e, dict) and e.get('event'):
            out.append(e)
    return out


def install(s):
    log_mark = len(endpoint_lines(s))
    name = staff_install(s, 'positive')
    probes, deadline = [], time.monotonic() + PROBE_SECONDS
    while time.monotonic() < deadline:
        probes.append(probe_next(s))
        if any(e['event'] in ('window-pinned', 'window-closed') for e in events(endpoint_lines(s)[log_mark:])):
            break
        time.sleep(1)
    # After the pin too: the runtime is still not the pinned source.
    probes += [probe_next(s) for _ in range(3)]
    o = await_end(s, name, 75 * 60)
    rf.write(lab(s) / 'install.json', dict(summary(o), logMark=log_mark, probes=probes))
    print('install: %s ended %s (%s); %d next-script probes from the site runtime answered %s' % (
        name, o['status'].get('phase'), o['status'].get('reason'), len(probes), sorted(set(probes))))


# The window opens before the worker's first write to the server, and the
# evidence names the enrollment by the POST the BMC took.
PREPARE_STEPS = ['install-window', 'install-enroll-root owner-guid', 'install-power-off', 'install-arm']
CERTIFICATES = '/redfish/v1/Systems/%s/Boot/Certificates' % SYSTEM


def enrollments(entries):
    return [e.get('effect') for e in rf.mutating(entries, SYSTEM) if e['path'].rstrip('/').startswith(CERTIFICATES)]


ROOT_EFFECTS = ['refused:owner-guid-missing', 'added:owner-guid', 'removed']


def prepare_problems(steps, entries):
    """Why the positive install does not show the worker preparing the
    server itself: it must send one refused enrollment and one with the
    owner GUID, remove the root once, power the server off once before
    powering it on twice, and name both prepare steps in its evidence, after
    the window and before the arm."""
    problems = []
    if steps[:4] != PREPARE_STEPS:
        problems.append('the evidence does not begin with %s: %s' % (', '.join(PREPARE_STEPS), steps[:4]))
    sent = enrollments(entries)
    if sent != ROOT_EFFECTS:
        problems.append('Boot.Certificates took %s, not one refused enrollment, one with the owner GUID and one removal' % sent)
    kinds = [e.get('resetType') for e in resets(entries)]
    if kinds != ['ForceOff', 'On', 'On']:
        problems.append('resets %s, not one power-off and two power-ons' % kinds)
    return problems


def verify(s):
    got = json.loads((lab(s) / 'install.json').read_text())
    base = json.loads((lab(s) / 'baseline.json').read_text())
    c = config(s)
    problems = []
    if got['phase'] != 'Succeeded':
        problems.append('phase %s (%s), not Succeeded' % (got['phase'], got['reason']))
    if got['firstBoot'].get('rootDiskSerial') != TARGET['diskSerial']:
        problems.append('firstBoot.rootDiskSerial %r, not the target disk' % got['firstBoot'].get('rootDiskSerial'))
    if got['firstBoot'].get('imageDigest') != c['imageDigest']:
        problems.append('firstBoot.imageDigest is not the pinned image')
    now = disks(s)
    if now['decoy'] != base['disks']['decoy']:
        problems.append('the decoy disk changed')
    if now['target'] == base['disks']['target']:
        problems.append('the target disk was not written')
    boot = system(s)['Boot']
    if boot['BootSourceOverrideEnabled'] != 'Disabled' or boot['BootSourceOverrideTarget'] not in ('None', '') or boot.get('HttpBootUri') not in (None, ''):
        problems.append('the boot override is not cleared: %s' % {k: boot.get(k) for k in ('BootSourceOverrideEnabled', 'BootSourceOverrideTarget')})
    entries = rf.audit(s)[base['auditLength']:]
    patches, ons = boot_mutations(entries), [e for e in resets(entries) if e.get('resetType') == 'On']
    if len(patches) != 2 or len(ons) != 2:
        problems.append('%d boot PATCHes and %d power-ons, not 2 and 2' % (len(patches), len(ons)))
    problems += prepare_problems(got.get('steps') or [], entries)
    if root_enrolled(s):
        problems.append('the boot root is still in Boot.Certificates after the install')
    lines = endpoint_lines(s)
    pinned = pin_problem(lines)
    if pinned:
        problems.append(pinned)
    probed = probe_problem(got.get('probes'), lines[got.get('logMark', 0):])
    if probed:
        problems.append(probed)
    store, _ = harness.site_store(s)
    if store is None or store.get('kept', {}).get('httpsinstall', 0):
        problems.append('the site store still holds a window record, or could not be read')
    if report_files(s, TARGET['uefiDisk']) is None:
        problems.append('no Debian root found on the target disk, so the restart negatives could not read one either')
    seed = seed_files(s, TARGET['uefiDisk'])
    problems += seed_problems(seed, DEVICE)
    booted = await_booted(s, TARGET['uefiDisk'])
    problems += booted_problems(booted, DEVICE)
    for line in booted_lines(seed, booted):
        print(line, flush=True)
    op = [o for o in rf.installs(s) if o['steps']]
    if op and len(op[-1]['steps']) > 11:
        problems.append('more than 11 journaled steps')
    rf.write(lab(s) / 'verify.json', {'problems': problems, 'disks': now, 'patches': len(patches), 'powerOns': len(ons), 'seed': seed, 'booted': booted,
                                      'enrollments': enrollments(entries), 'resets': [e.get('resetType') for e in resets(entries)]})
    if problems:
        rf.die('verify: ' + '; '.join(problems))
    fault(s, 'clear')
    status, _, _ = redfish(s, 'POST', CERTIFICATES, {'CertificateString': c['rootPEM'], 'CertificateType': 'PEM'})
    if status != 201 or not root_enrolled(s):
        rf.die('verify: the boot root could not be enrolled again for the negatives: %d' % status)
    print('verify: Succeeded from the first-boot report on %s; decoy unchanged; override cleared; window record gone; '
          'window pinned to target A through its loader URL; %d next-script probes from the site runtime all answered 404' % (TARGET['diskSerial'], len(got['probes'])))
    print('verify: the worker enrolled the boot root on its second request, with the owner GUID, powered the server off itself, and removed the root after the install')


# Each negative's own cause: the worker's failure message must begin with one
# of these (internal/site/redfishwork/httpsinstall.go). undo may append why
# it could not show the override cleared or the window closed. The reason
# alone proves nothing: about fifteen refusals share TargetUnsupported.
UNKNOWN_OUTCOME = ("the boot endpoint already holds this operation's install window, so an earlier site process may have begun the install;"
                   " power was left as it was and the outcome is unknown",
                   "the install window's record is gone; the install's outcome is unknown")
CAUSES = {
    'neg-secure-boot': ('TargetUnsupported', ('Secure Boot is on; firmware would refuse the unsigned loader.',)),
    'neg-firmware-trust': ('StepFailed', ('the fetch window ended before an installer reported: firmware took the one-time HTTP boot override, and no request for the loader reached the boot endpoint',)),
    'neg-wrong-uuid': ('StepFailed', ('the installer failed before writing the disk: system-uuid-mismatch',)),
    'neg-site-restart': ('StepFailed', UNKNOWN_OUTCOME),
}
NEGATIVES = tuple(CAUSES)
POWER_RETURN = 'the server was shown powered off, as it was before the install'
# httpsboot.InstallFetchWindow. neg-firmware-trust ends when it expires: the
# window opens after admission, and the worker notices within a poll and
# undoes within a few minutes more.
FETCH_WINDOW = 20 * 60
FETCH_WINDOW_SLACK = 5 * 60
# The public loader and a window's loader URL, which carries the boot secret.
WINDOW_LOADER = 'window-loader'
LOADER_ROUTES = ('loader', 'loader-head', WINDOW_LOADER, 'window-loader-head')
ENDPOINT_LOG = '/var/lib/fleet-lab/boot-https/endpoint.log'


def seconds(record):
    if not record.get('admittedAt') or not record.get('finishedAt'):
        return None
    return (stamp(record['finishedAt']) - stamp(record['admittedAt'])).total_seconds()


def cause_problem(label, record):
    """Why a negative's recorded outcome does not prove its own cause, or
    None when it does."""
    reason, messages = CAUSES[label]
    message = record.get('message') or ''
    if record.get('phase') != 'Failed':
        return '%s ended %s, not Failed' % (label, record.get('phase'))
    if record.get('reason') != reason:
        return '%s failed with reason %s, not %s' % (label, record.get('reason'), reason)
    if not any(message.startswith(m) for m in messages):
        return '%s failed for another cause: %r' % (label, message)
    if label == 'neg-secure-boot':
        # Refused before the first write: a running server with no boot
        # root is sent nothing, and the endpoint holds no window for it.
        for key, want in (('enrollments', []), ('resets', []), ('patches', 0), ('windowsOpened', 0), ('windowsLeftOpen', 0),
                          ('poweredOn', True), ('rootEnrolled', False)):
            if record.get(key) != want:
                return 'neg-secure-boot: %s is %r, not %r' % (key, record.get(key), want)
        if 'before failing' in message:
            return 'neg-secure-boot: the worker says it changed the server: %r' % message
    if label == 'neg-firmware-trust':
        if record.get('loaderRequests') != 0:
            return 'neg-firmware-trust: the endpoint served the loader %r times; firmware fetched it' % record.get('loaderRequests')
        took = seconds(record)
        if took is None or not FETCH_WINDOW <= took <= FETCH_WINDOW + FETCH_WINDOW_SLACK:
            return 'neg-firmware-trust: failed %s s after admission, not when the %d s fetch window expired' % (took, FETCH_WINDOW)
    if label == 'neg-site-restart':
        for key, want in (('arms', 1), ('decoyUnchanged', True), ('overrideCleared', True), ('reportRequests', 0),
                          ('targetWritten', True), ('debianRoot', True), ('postFaultTargetRoutes', ['other'])):
            if record.get(key) != want:
                return '%s: %s is %r, not %r' % (label, key, record.get(key), want)
        if not record.get('disarmed') or record.get('reportFilesLeft') != []:
            return '%s: the installer wrote the target and left its first-boot report armed: %s' % (label, record.get('reportFilesLeft'))
    return None


def endpoint_lines(s):
    r = rf.runtime(s, 'cat', ENDPOINT_LOG, check=False)
    return r.stdout.splitlines() if r.returncode == 0 else []


def deliveries(lines):
    """The endpoint's request records among its log lines: route, time
    and source, never a URL."""
    out = []
    for line in lines:
        try:
            e = json.loads(line)
        except ValueError:
            continue
        if isinstance(e, dict) and e.get('route') and e.get('at'):
            out.append(e)
    return out


def pin_problem(lines):
    """Why the endpoint's log does not show it learned target A's address
    from the window's loader URL. Neither the endpoint nor the site is
    configured with the address, and only a GET of the loader URL that
    carries the window's boot secret may pin a window: so each pin must be
    to target A and be followed by a complete window-loader delivery to it,
    and no next script may be served before the first pin."""
    pins = loaders = 0
    for line in lines:
        try:
            e = json.loads(line)
        except ValueError:
            continue
        if not isinstance(e, dict):
            continue
        if e.get('event') == 'window-pinned':
            if e.get('source') != TARGET['ip']:
                return 'the endpoint pinned an install window to a source other than target A'
            pins += 1
        elif e.get('route') == 'next' and e.get('at') and not pins:
            return 'the endpoint served a next script before any window was pinned'
        elif e.get('route') == WINDOW_LOADER and e.get('at') and e.get('complete') is True and e.get('source') == TARGET['ip'] and loaders < pins:
            loaders += 1
    if not pins:
        return 'the endpoint pinned no install window to a source'
    if loaders < pins:
        return 'the endpoint pinned %d install windows and served target A %d window loaders after them: a pin did not come from the loader URL that carries the boot secret' % (pins, loaders)
    return None


# Routes that say nothing about a window, whoever asks.
PUBLIC_ROUTES = ('loader', 'loader-head', 'marker')


def probe_problem(probes, lines):
    """Why the next-script requests the install step made from the site
    runtime do not show that a caller without the boot secret gets nothing:
    every one must have been answered 404, the endpoint must have recorded
    each as an unknown path and never as a next script, and at least one
    must have reached it while the window was open and not yet pinned."""
    if not probes:
        return 'the install step made no next-script request from the site runtime'
    if any(p != '404' for p in probes):
        return 'a next-script request from the site runtime was answered %s, not 404' % sorted(set(probes) - {'404'})
    opened = pinned = False
    unpinned = 0
    for line in lines:
        try:
            e = json.loads(line)
        except ValueError:
            continue
        if not isinstance(e, dict):
            continue
        if e.get('event') == 'window-opened':
            opened = True
        elif e.get('event') == 'window-pinned':
            pinned = True
        elif e.get('source') == BRIDGE and e.get('at'):
            if e.get('route') in PUBLIC_ROUTES:
                continue
            if e.get('route') != 'other':
                return 'the endpoint answered the site runtime on route %s' % e.get('route')
            unpinned += opened and not pinned
    if not unpinned:
        return 'no next-script request from the site runtime reached the endpoint while the window was open and unpinned'
    return None


def post_fault_target_routes(lines, fault_at):
    # The closed window logs the installer's refused written status as
    # other. Any later request, including a refused first-boot report,
    # must make the restart negative fail. Paths and tokens stay private.
    return [e['route'] for e in deliveries(lines)
            if e.get('source') == TARGET['ip'] and stamp(e['at']) > stamp(fault_at)]


def routes(lines):
    return [e['route'] for e in deliveries(lines)]


def window_events(lines):
    """How many install windows the endpoint opened among its log lines,
    and how many of those it has not closed."""
    opened, closed = [], set()
    for line in lines:
        try:
            e = json.loads(line)
        except ValueError:
            continue
        if not isinstance(e, dict):
            continue
        if e.get('event') == 'window-opened':
            opened.append(e.get('window'))
        elif e.get('event') == 'window-closed':
            closed.add(e.get('window'))
    return len(opened), len([w for w in opened if w not in closed])


def gpt_partitions(table):
    """(first byte, length in bytes) of each partition in a GPT read from
    the disk's first 34 sectors."""
    if table[512:520] != b'EFI PART':
        return []
    start, count, size = (int.from_bytes(table[512 + o:512 + o + n], 'little') for o, n in ((72, 8), (80, 4), (84, 4)))
    out = []
    for i in range(count):
        entry = table[start * 512 + i * size:start * 512 + (i + 1) * size]
        if len(entry) < 48 or not any(entry[:16]):
            continue
        first, last = int.from_bytes(entry[32:40], 'little'), int.from_bytes(entry[40:48], 'little')
        out.append((first * 512, (last - first + 1) * 512))
    return out


# The installed root's first-boot report: its config, which holds the
# report token, and the unit link that runs it (internal/osinstall/seed.go).
REPORT_FILES = ('/etc/fleet/report.json', '/etc/systemd/system/multi-user.target.wants/fleet-first-boot-report.service')


def root_probe(s, path, *mode):
    """The disk probe's answer for the first partition of the target disk
    that holds a Debian root, or None when none does."""
    table = base64.b64decode(rf.runtime(s, 'sh', '-c', 'dd if="$1" bs=512 count=34 status=none | base64 -w0', 'sh', path).stdout)
    probe = pathlib.Path('hack/multiplane/https_install_disk.py').read_text()
    for offset, length in gpt_partitions(table):
        r = rf.runtime(s, 'python3', '-c', probe, *mode, path, str(offset), str(length), check=False)
        if r.returncode:
            rf.die('could not read the target partition (probe exit %s); what it holds is unproven' % r.returncode)
        try:
            found = json.loads(r.stdout)
        except ValueError:
            rf.die('target partition probe returned unreadable evidence')
        if found is not None:
            return found
    return None


def report_files(s, path):
    """Which first-boot report files the target disk's installed Debian
    root holds, read with debugfs from a copy of each partition, or None
    when no partition holds a Debian root: never written, or wiped."""
    left = root_probe(s, path)
    if left is not None and (not isinstance(left, list) or any(f not in REPORT_FILES for f in left)):
        rf.die('target partition probe returned invalid report-file evidence')
    return left


def booted_state(s, path):
    """What the first boot left on the installed root, read from a copy
    whose journal is replayed. None when there is no Debian root."""
    return root_probe(s, path, '--booted')


# How long verify waits for cloud-init's final stage to end on the
# installed OS after the first-boot report, which comes before it.
CLOUD_INIT_WAIT = 15 * 60


def await_booted(s, path):
    """The first-boot state once cloud-init's result is on the disk, or the
    last state read when the wait ends."""
    deadline, state = time.monotonic() + CLOUD_INIT_WAIT, None
    while time.monotonic() < deadline:
        state = booted_state(s, path)
        if state and state.get('result') is not None:
            return state
        time.sleep(30)
    return state


def booted_problems(state, device):
    """Why the installed OS's first boot does not show cloud-init ran from
    Fleet's seed, read Fleet's datasource file last, ended with no error
    and applied the Device's hostname, or [] when it does."""
    if not isinstance(state, dict):
        return ['no Debian root found on the target disk to read the first boot from']
    problems = []
    configs = [n for n in state.get('cloudCfgD') or [] if n.endswith('.cfg')]
    if not configs or sorted(configs)[-1] != pathlib.PurePosixPath(DATASOURCE).name:
        problems.append('the datasource file does not sort last among the image\'s cloud.cfg.d files: %s' % configs)
    result = state.get('result')
    if result is None:
        problems.append('cloud-init wrote no result.json within %ds of the first-boot report' % CLOUD_INIT_WAIT)
    else:
        if not str(result.get('datasource') or '').startswith('DataSourceNoCloud'):
            problems.append('cloud-init ran from %r, not DataSourceNoCloud' % result.get('datasource'))
        if result.get('errors') != 0:
            problems.append('cloud-init ended with %r errors' % result.get('errors'))
    stages = (state.get('status') or {}).get('stageErrors')
    if not stages or any(stages.values()):
        problems.append('cloud-init\'s stages did not all end with no error: %r' % stages)
    if not re.fullmatch(r'fleet-[0-9a-f]{16}', state.get('instanceID') or ''):
        problems.append('cloud-init\'s instance-id is %r, not this window\'s' % state.get('instanceID'))
    hostname = expected_hostname(device)
    if hostname and state.get('hostname') not in (hostname, hostname.split('.')[0]):
        problems.append('/etc/hostname is %r, not the Device\'s name %r' % (state.get('hostname'), hostname))
    return problems


def seed_files(s, path):
    """The installed root's seed files: each one's mode, and the content of
    meta-data and the datasource file. None when there is no Debian root."""
    return root_probe(s, path, '--seed')


# The seed every installation writes (internal/osinstall/seed.go).
SEED_DIR = '/var/lib/cloud/seed/nocloud'
DATASOURCE = '/etc/cloud/cloud.cfg.d/99-fleet-datasource.cfg'
DATASOURCE_CONFIG = 'datasource_list:\n  - NoCloud\n'
SEED_MODES = {SEED_DIR: '0700', SEED_DIR + '/meta-data': '0644', SEED_DIR + '/user-data': '0600',
              SEED_DIR + '/network-config': '0644', DATASOURCE: '0644'}
HOST_LABEL = re.compile(r'^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$')


def expected_hostname(device):
    """The worker's rule: the Device's whole name when every dot-separated
    label of it is a hostname label, and otherwise none."""
    if not device or len(device) > 253 or not all(HOST_LABEL.match(label) for label in device.split('.')):
        return None
    return device


def booted_lines(seed, booted):
    """The run output that records what the real image holds."""
    seed, booted = seed or {}, booted or {}
    meta = ((seed.get(SEED_DIR + '/meta-data') or {}).get('data') or '').strip().replace('\n', '; ')
    modes = ', '.join('%s %s' % (pathlib.PurePosixPath(p).name, (seed.get(p) or {}).get('mode')) for p in SEED_MODES)
    return ['verify: seed: meta-data %s' % meta,
            'verify: seed: modes %s' % modes,
            'verify: seed: cloud.cfg.d %s; ds-identify.cfg present: %s' % (booted.get('cloudCfgD'), booted.get('dsIdentifyCfg')),
            'verify: seed: datasource_list set in %s' % json.dumps(booted.get('datasourceList'), sort_keys=True),
            'verify: first boot: /etc/hostname %r, instance-id %r' % (booted.get('hostname'), booted.get('instanceID')),
            'verify: first boot: result %s; status %s' % (json.dumps(booted.get('result'), sort_keys=True), json.dumps(booted.get('status'), sort_keys=True))]


def seed_problems(seed, device):
    """Why the installed root's seed is not what every installation writes
    for this Device, or [] when it is."""
    if not isinstance(seed, dict):
        return ['no Debian root found on the target disk to read the seed from']
    problems = []
    for path, mode in SEED_MODES.items():
        got = (seed.get(path) or {}).get('mode')
        if got != mode:
            problems.append('%s mode %s, not %s' % (path, got, mode))
    data = (seed.get(DATASOURCE) or {}).get('data')
    if data != DATASOURCE_CONFIG:
        problems.append('the datasource file holds %r, not NoCloud only' % data)
    meta = (seed.get(SEED_DIR + '/meta-data') or {}).get('data') or ''
    lines = meta.splitlines()
    if not lines or not re.fullmatch(r'instance-id: fleet-[0-9a-f]{16}', lines[0]):
        problems.append('meta-data does not begin with the window\'s instance-id: %r' % meta)
    hostname = expected_hostname(device)
    want = ['local-hostname: "%s"' % hostname] if hostname else []
    if lines[1:] != want:
        problems.append('meta-data names the host %r, not %r' % (lines[1:], want))
    return problems


def power_problem(label, out, power_returned):
    kinds, message = out['resets'], out.get('message') or ''
    on = kinds.index('On') if 'On' in kinds else len(kinds)
    if out['enrollments'] or 'ForceOff' in kinds[:on]:
        return '%s: the worker prepared a server that needed nothing: enrollments %s, resets %s' % (label, out['enrollments'], kinds)
    if power_returned and not (kinds[on:] == ['On', 'ForceOff'] and POWER_RETURN in message):
        return '%s: the worker did not power the server off again after an empty fetch window: resets %s, message %r' % (label, kinds, message)
    if not power_returned and ('ForceOff' in kinds[on:] or POWER_RETURN in message):
        return '%s: the worker powered the server off after powering it on: resets %s, message %r' % (label, kinds, message)
    return None


def refused(s, label, prepare, undo, sent_nothing=True, disks_unchanged=True, power_returned=False, timeout=75 * 60, observe=None):
    """Run one negative: prepare the fault, create the install, require
    Failed for its own cause, then check what reached the BMC and the
    disks. Only the BMC requests between the fault and the install's end
    count, so the fault's own setup and undo are not taken for the
    worker's. observe, when given, reads more of the server's state at the
    install's end, before the undo."""
    before = disks(s)
    prepare()
    mark, log_mark = len(rf.audit(s)), len(endpoint_lines(s))
    extra = {}
    try:
        o = await_end(s, staff_install(s, label), timeout)
        entries = rf.audit(s)[mark:]
        lines = endpoint_lines(s)[log_mark:]
        served = routes(lines)
        if observe:
            extra = observe(lines)
    finally:
        undo()
    out = dict(summary(o), patches=len(boot_mutations(entries)), resets=[e.get('resetType') for e in resets(entries)],
               enrollments=enrollments(entries), loaderRequests=sum(r in LOADER_ROUTES for r in served), **extra)
    rf.write(lab(s) / ('%s.json' % label), out)
    problem = cause_problem(label, out)
    if problem:
        rf.die(problem)
    problem = power_problem(label, out, power_returned)
    if problem:
        rf.die(problem)
    if sent_nothing and (out['patches'] or out['resets']):
        rf.die('%s: the worker sent %d boot PATCHes and resets %s' % (label, out['patches'], out['resets']))
    if disks_unchanged and disks(s) != before:
        rf.die('%s: a lab disk changed' % label)
    print('%s: Failed (%s): %s; %d boot PATCHes, resets %s, %d loader requests' % (
        label, out['reason'], out['message'], out['patches'], out['resets'], out['loaderRequests']))


def neg_secure_boot(s):
    """A refusal before the first write, end to end: target A is running,
    holds no boot root and reports Secure Boot on. The install must fail for
    Secure Boot with no certificate POST, no reset, no boot PATCH and no
    window. The undo enrolls the root again, as verify left it, for the
    negatives that follow."""
    def prepare():
        for member in certificates(s):
            status, _, _ = redfish(s, 'DELETE', member)
            if status not in (200, 204):
                rf.die('Boot.Certificates refused to remove %s: %d' % (member, status))
        if root_enrolled(s):
            rf.die('neg-secure-boot: the boot root is still in Boot.Certificates')
        fault(s, 'secure-boot', SYSTEM)
        reset(s, 'On')
        if system(s)['PowerState'] != 'On':
            rf.die('neg-secure-boot: target A is not powered on')

    def observe(lines):
        opened, left = window_events(lines)
        return {'windowsOpened': opened, 'windowsLeftOpen': left, 'poweredOn': system(s)['PowerState'] == 'On', 'rootEnrolled': root_enrolled(s)}

    def undo():
        fault(s, 'clear')
        reset(s, 'ForceOff')
        status, _, _ = redfish(s, 'POST', CERTIFICATES, {'CertificateString': config(s)['rootPEM'], 'CertificateType': 'PEM'})
        if status != 201 or not root_enrolled(s):
            rf.die('neg-secure-boot: the boot root could not be enrolled again: %d' % status)

    refused(s, 'neg-secure-boot', prepare, undo, observe=observe)


def neg_firmware_trust(s):
    if not root_enrolled(s):
        rf.die('neg-firmware-trust: Boot.Certificates does not hold the boot root, so a refused loader would prove nothing')
    refused(s, 'neg-firmware-trust', lambda: fault(s, 'withhold-cacerts', SYSTEM), lambda: reset(s, 'ForceOff'), sent_nothing=False,
            power_returned=True)


def neg_wrong_uuid(s):
    refused(s, 'neg-wrong-uuid', lambda: fault(s, 'smbios-uuid', SYSTEM, '00000000-0000-4000-8000-00000000f1ee'),
            lambda: reset(s, 'ForceOff'), sent_nothing=False)


def fences(s):
    return {op.get('fence') for op in rf.installs(s, pending_ok=True)}


def await_step(s, step, earlier, timeout=900):
    """Wait until an installation the site journaled after earlier, a set
    of fences, reaches step. An earlier install's journal already holds
    every step, so it must not count."""
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        for op in rf.installs(s, pending_ok=True):
            if op.get('fence') not in earlier and rf.done(op, step):
                return op
        time.sleep(5)
    rf.die('no new installation journaled %s within %ds' % (step, timeout))


def await_started(s, log_mark, timeout=900):
    """Wait until the installer posted its first status, started, after
    the mark: from then on it downloads and writes without asking the
    endpoint again until it posts written."""
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if 'install-status' in routes(endpoint_lines(s)[log_mark:]):
            return
        time.sleep(5)
    rf.die('the installer did not post started within %ds' % timeout)


def restart_site(s):
    """Stop the site container alone; the kubelet starts it again with an
    empty store. Deleting the Pod would also take the lab's runtime
    container, and with it the target VM, the boot endpoint and the UEFI
    variable stores, which a real site restart never touches."""
    pods = json.loads(rf.kubectl(s, '-n', rf.SITE, 'get', 'pod', '-l', 'app.kubernetes.io/name=fleet-site', '-o', 'json').stdout)['items']
    ids = [c['containerID'].split('://', 1)[1] for p in pods for c in p['status'].get('containerStatuses', []) if c['name'] == 'site' and c.get('containerID')]
    if len(ids) != 1:
        rf.die('neg-site-restart: found %d site containers, not one' % len(ids))
    node = (s / 'prefix').read_text().strip() + '-cell-control-plane'
    subprocess.run(['docker', 'exec', node, 'crictl', 'stop', ids[0]], check=True, timeout=120, stdout=subprocess.DEVNULL)
    print('neg-site-restart: stopped the site container; the kubelet restarts it', flush=True)


def await_target_settled(s, log_mark, fault_at, timeout=30 * 60):
    """Wait, without touching power, until the target powered itself off,
    or the installer has made its last request after the fault (it posts
    written once and halts with power on whatever the answer) and the
    target disk has stopped changing. Returns how it settled."""
    deadline = time.monotonic() + timeout
    after, last = stamp(fault_at), None
    while time.monotonic() < deadline:
        if system(s)['PowerState'] == 'Off':
            return 'powered off'
        asked = [e for e in deliveries(endpoint_lines(s)[log_mark:]) if e.get('source') == TARGET['ip'] and stamp(e['at']) > after]
        if asked:
            digest = disks(s)['target']
            if digest == last:
                return 'installer stopped after its %s request at %s; power left on' % (asked[-1]['route'], asked[-1]['at'])
            last = digest
        time.sleep(30)
    rf.die('the target neither powered off nor made a request after the fault and settled within %ds' % timeout)


def restarted(s, label, fault):
    """A restart negative: the fault strikes once the installer has posted
    started, so the installer downloads and writes the target while the
    site fails the install. Nothing powers the target off until it has
    settled on its own; then the decoy, the boot override, the endpoint's
    request log and the installed root show what is left."""
    before, mark, earlier, log_mark = disks(s), len(rf.audit(s)), fences(s), len(endpoint_lines(s))
    name = staff_install(s, label)
    await_step(s, 'install-power-on', earlier)
    await_started(s, log_mark)
    fault_at = rf.now()
    fault()
    o = await_end(s, name, 75 * 60)
    how = await_target_settled(s, log_mark, fault_at)
    entries = rf.audit(s)[mark:]
    arms = [e for e in boot_mutations(entries) if (e.get('boot') or {}).get('BootSourceOverrideTarget') == 'UefiHttp']
    now = disks(s)
    boot = system(s)['Boot']
    left = report_files(s, TARGET['uefiDisk'])
    lines = endpoint_lines(s)[log_mark:]
    served = routes(lines)
    out = dict(summary(o), faultAt=fault_at, arms=len(arms), settled=how, targetWritten=now['target'] != before['target'],
               decoyUnchanged=now['decoy'] == before['decoy'],
               overrideCleared=boot['BootSourceOverrideEnabled'] == 'Disabled' and boot.get('HttpBootUri') in (None, ''),
               reportRequests=served.count('report'), postFaultTargetRoutes=post_fault_target_routes(lines, fault_at),
               debianRoot=left is not None, reportFilesLeft=left, disarmed=left == [],
               targetRequests=[e['route'] for e in deliveries(endpoint_lines(s)[log_mark:]) if e.get('source') == TARGET['ip']])
    rf.write(lab(s) / ('%s.json' % label), out)
    problem = cause_problem(label, out)
    if problem:
        rf.die(problem)
    print('%s: Failed (%s): %s' % (label, out['reason'], out['message']))
    print('%s: fault at %s, admitted at %s' % (label, fault_at, out['admittedAt']))
    print('%s: target %s: %s' % (label, how, ' '.join(out['targetRequests'])))
    print('%s: one arm; target %s; decoy unchanged; override cleared; no request after the refused written status' % (
        label, ('written, Debian root present, report files left %s' % out['reportFilesLeft'] if out['debianRoot'] else 'written, no Debian root left')
        if out['targetWritten'] else 'unwritten'))
    reset(s, 'ForceOff')


def neg_site_restart(s):
    restarted(s, 'neg-site-restart', lambda: restart_site(s))


ENDPOINT_RESTART = 'endpoint-restart'


def restart_problem(record, image_digest=None):
    """Why an install whose endpoint was restarted is not the install of an
    endpoint that was not, or None."""
    if record.get('phase') != 'Succeeded':
        return '%s ended %s (%s): %s' % (ENDPOINT_RESTART, record.get('phase'), record.get('reason'), record.get('message'))
    first = record.get('firstBoot') or {}
    if first.get('rootDiskSerial') != TARGET['diskSerial'] or (image_digest and first.get('imageDigest') != image_digest):
        return '%s: the first-boot report names %r and %r, not the target disk and the pinned image' % (ENDPOINT_RESTART, first.get('rootDiskSerial'), first.get('imageDigest'))
    for key, want in (('endpointStarts', 1), ('arms', 1), ('windowsOpened', 1), ('windowsLeftOpen', 0), ('windowRecords', 0),
                      ('decoyUnchanged', True), ('overrideCleared', True), ('targetWritten', True)):
        if record.get(key) != want:
            return '%s: %s is %r, not %r' % (ENDPOINT_RESTART, key, record.get(key), want)
    if not record.get('faultAt'):
        return '%s: the endpoint was not restarted after the installer posted started' % ENDPOINT_RESTART
    # The new process took what the old one would have: the installer's
    # written status and the installed system's report.
    after = record.get('postFaultTargetRoutes') or []
    for route in ('install-status', 'report'):
        if route not in after:
            return '%s: target A made no %s request after the restart: %s' % (ENDPOINT_RESTART, route, after)
    return None


def endpoint_restart(s):
    """The endpoint stops and starts once the installer has posted started.
    The new process holds nothing of its own: it loads the window from the
    cell's API. The installer and the installed system ask again until it
    answers, and the install ends as one that was not interrupted."""
    before, mark, earlier, log_mark = disks(s), len(rf.audit(s)), fences(s), len(endpoint_lines(s))
    name = staff_install(s, ENDPOINT_RESTART)
    await_step(s, 'install-power-on', earlier)
    await_started(s, log_mark)
    fault_at = rf.now()
    subprocess.run(['bash', 'hack/https-install-lab/endpoint.sh', 'restart', str(s)], check=True, timeout=300)
    o = await_end(s, name, 75 * 60)
    entries = rf.audit(s)[mark:]
    arms = [e for e in boot_mutations(entries) if (e.get('boot') or {}).get('BootSourceOverrideTarget') == 'UefiHttp']
    now, boot = disks(s), system(s)['Boot']
    lines = endpoint_lines(s)[log_mark:]
    opened, left = window_events(lines)
    store, _ = harness.site_store(s)
    out = dict(summary(o), faultAt=fault_at, arms=len(arms), targetWritten=now['target'] != before['target'], decoyUnchanged=now['decoy'] == before['decoy'],
               overrideCleared=boot['BootSourceOverrideEnabled'] == 'Disabled' and boot.get('HttpBootUri') in (None, ''),
               endpointStarts=len([e for e in events(lines) if e.get('event') == 'serving']), windowsOpened=opened, windowsLeftOpen=left,
               windowRecords=None if store is None else store.get('kept', {}).get('httpsinstall', 0),
               postFaultTargetRoutes=post_fault_target_routes(lines, fault_at))
    rf.write(lab(s) / ('%s.json' % ENDPOINT_RESTART), out)
    problem = restart_problem(out, config(s)['imageDigest'])
    if problem:
        rf.die(problem)
    print('%s: Succeeded from the first-boot report; the endpoint restarted at %s, admitted at %s' % (ENDPOINT_RESTART, fault_at, out['admittedAt']))
    print('%s: one arm; one window opened and closed; target written; decoy unchanged; override cleared; target requests after the restart: %s' % (
        ENDPOINT_RESTART, ' '.join(out['postFaultTargetRoutes'])))
    reset(s, 'ForceOff')


def stamp(value):
    """An RFC 3339 time, its fraction cut to the microseconds Python reads."""
    return datetime.datetime.fromisoformat(re.sub(r'(\.\d{6})\d+', r'\1', value).replace('Z', '+00:00'))


def timeline(s, name):
    """When the positive install crossed each step, from the operation's own
    journal and the endpoint's request log captured right after verify."""
    o = json.loads(provider(s, 'get', 'deviceinstallation', name, '-o', 'json').stdout)
    steps = {st['name'].split()[0]: stamp(st['completedAt']) for st in o['status']['evidence']['steps']}
    seen = {}
    log = s / 'evidence' / 'https-install-positive' / 'endpoint.log'
    statuses = []
    for line in log.read_text().splitlines():
        try:
            e = json.loads(line)
        except ValueError:
            continue
        route = e.get('route')
        if route == 'window-loader':
            route = 'loader'
        if route == 'install-status':
            statuses.append(stamp(e['at']))
        elif route in ('loader', 'install-config', 'report') and route not in seen:
            seen[route] = stamp(e['at'])
    if len(statuses) < 2 or not all(k in seen for k in ('loader', 'install-config', 'report')):
        rf.die('the endpoint log does not show the positive install\'s loader, config, two statuses and report')
    marks = [('window open', steps['install-window']), ('power on', steps['install-power-on']), ('loader fetched', seen['loader']),
             ('installer started', statuses[0]), ('written', statuses[1]), ('override restored', steps['install-restore']),
             ('disk boot', steps['disk-power-on']), ('report received', seen['report']), ('report verified', steps['install-report-verified'])]
    start = marks[0][1]
    return [{'step': label, 'at': at.isoformat(), 'secondsFromWindowOpen': round((at - start).total_seconds(), 1)} for label, at in marks]


def evidence(s):
    """Check every outcome the run recorded and write the allowlisted
    summary that teardown requires."""
    positive = json.loads((lab(s) / 'install.json').read_text())
    if positive['phase'] != 'Succeeded':
        rf.die('the positive install did not succeed')
    negatives = {}
    for label in NEGATIVES:
        path = lab(s) / ('%s.json' % label)
        if not path.exists():
            rf.die('%s has no recorded outcome' % label)
        got = json.loads(path.read_text())
        problem = cause_problem(label, got)
        if problem:
            rf.die(problem)
        negatives[label] = {k: got[k] for k in ('phase', 'reason', 'message', 'patches', 'resets', 'enrollments', 'windowsOpened', 'windowsLeftOpen', 'poweredOn', 'rootEnrolled',
                                                 'loaderRequests', 'arms', 'settled', 'targetWritten',
                                                 'decoyUnchanged', 'overrideCleared', 'reportRequests', 'postFaultTargetRoutes', 'debianRoot', 'reportFilesLeft', 'disarmed', 'targetRequests') if k in got}
        if got.get('faultAt') and got.get('admittedAt'):
            negatives[label]['faultSecondsAfterAdmission'] = round((stamp(got['faultAt']) - stamp(got['admittedAt'])).total_seconds(), 1)
        if label == 'neg-firmware-trust':
            negatives[label]['secondsAdmittedToFailed'] = seconds(got)
    path = lab(s) / ('%s.json' % ENDPOINT_RESTART)
    if not path.exists():
        rf.die('%s has no recorded outcome' % ENDPOINT_RESTART)
    across = json.loads(path.read_text())
    problem = restart_problem(across, config(s)['imageDigest'])
    if problem:
        rf.die(problem)
    steps = timeline(s, positive['name'])
    checked = json.loads((lab(s) / 'verify.json').read_text())
    prepared = {'steps': positive.get('steps'), 'enrollments': checked.get('enrollments'), 'resets': checked.get('resets')}
    record = {'observedAt': rf.now(), 'device': DEVICE, 'positive': dict({k: positive.get(k) for k in ('phase', 'reason', 'message', 'firstBoot')}, prepared=prepared),
              'timeline': steps, 'negatives': negatives,
              'endpointRestart': dict({k: across.get(k) for k in ('phase', 'reason', 'message', 'firstBoot', 'arms', 'endpointStarts', 'windowsOpened', 'windowsLeftOpen', 'windowRecords',
                                                                 'targetWritten', 'decoyUnchanged', 'overrideCleared', 'postFaultTargetRoutes')},
                                      faultSecondsAfterAdmission=round((stamp(across['faultAt']) - stamp(across['admittedAt'])).total_seconds(), 1))}
    rf.write(s / 'evidence' / 'https-install.json', record)
    rf.write(s / 'evidence' / 'summary.json', {
        'schemaVersion': 3, 'acceptance': 'evidence-verified', 'suite': 'https-install', 'observedAt': rf.now(), 'prefix': (s / 'prefix').read_text().strip(),
        'qualification': {'nativeMiloProjectAPIs': True, 'siteProcessExecution': True, 'redfish': 'DMTF Redfish Interface Emulator 1.2.2 + lab-only adapter',
                          'uefiHttpsBoot': True, 'firstBootReport': True, 'physicalHardware': False, 'physicalBMC': False,
                          'vendorRedfishQualified': False, 'productionAuthority': False},
        'scenarios': {'httpsInstall': 'https-install.json'}})
    for m in steps:
        print('evidence: %-18s +%6.1fs' % (m['step'], m['secondsFromWindowOpen']))
    for k, v in negatives.items():
        print('evidence: %-20s %s: %s' % (k, v['phase'], v['message']))
    print('evidence: %-20s %s across a restart of the endpoint' % (ENDPOINT_RESTART, across['phase']))
    print('evidence: positive Succeeded from a powered-on server with no boot root enrolled; every negative failed for its own cause')


STEPS = {'bridge': bridge, 'preflight': preflight, 'baseline': baseline, 'unprepared': unprepared, 'install': install, 'verify': verify,
         'neg-secure-boot': neg_secure_boot, 'neg-firmware-trust': neg_firmware_trust,
         'neg-wrong-uuid': neg_wrong_uuid, 'neg-site-restart': neg_site_restart, ENDPOINT_RESTART: endpoint_restart,
         'evidence': evidence}


def main():
    if len(sys.argv) != 3 or sys.argv[1] not in STEPS:
        raise SystemExit('usage: https_install_steps.py {%s} STATE' % ','.join(STEPS))
    os.umask(0o077)
    STEPS[sys.argv[1]](pathlib.Path(sys.argv[2]))


if __name__ == '__main__':
    main()
