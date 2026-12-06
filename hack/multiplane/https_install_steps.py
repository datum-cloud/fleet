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
  enroll-root        add the boot root to target A's Boot.Certificates
  baseline           target A Off, override Disabled, decoy and target disks
                     hashed, audit marked
  install            create one staff DeviceInstallation and wait for it to
                     end; record its phase, reason and evidence
  verify             Succeeded, firstBoot names the target disk, the decoy is
                     unchanged, the override is cleared, the window is closed
                     and the site store holds no window record
  neg-already-on     target On before the run: Failed, nothing sent
  neg-not-enrolled   the root removed from Boot.Certificates: Failed, nothing
                     sent
  neg-firmware-trust the BMC lists the root but the firmware is not given it:
                     no delivery, Failed, both disks unchanged
  neg-wrong-uuid     the guest's SMBIOS UUID differs: the installer refuses,
                     Failed, both disks unchanged
  neg-site-restart   the site Pod deleted after install-power-on: the rerun
                     ends unproven, no second arm, no second write
  neg-endpoint-restart  the endpoint restarted after power-on: Failed, never
                     Succeeded

A report from another source carrying the right token (contract section 5)
is not run here: the lab's view of the site store never carries the report
token, by design, so no lab step can forge one. The endpoint's unit tests
own that case.

Written against the frozen contract (docs/development/https-install-contract.md)
and never yet executed end to end; docs/operations/https-install.md says what
ran.
"""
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
    """The run's inputs: the pinned image, the installer digest and the boot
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
    need(inputs.exists(), 'inputs.json (pinned image URL and digest, installer digest, boot root)')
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
        code = rf.runtime(s, 'sh', '-c', 'command -v openssl && command -v mkfs.ext4', check=False).returncode
        need(code == 0, 'openssl and mkfs.ext4 in the site runtime (hack/local-vm/Containerfile)')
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


def enroll_root(s):
    pem = config(s)['rootPEM']
    want = hashlib.sha256(ssl.PEM_cert_to_DER_cert(pem)).hexdigest()
    for member in certificates(s):
        _, doc, _ = redfish(s, 'GET', member)
        if hashlib.sha256(ssl.PEM_cert_to_DER_cert(doc['CertificateString'])).hexdigest() == want:
            print('enroll-root: the boot root is already in Boot.Certificates')
            return
    status, _, _ = redfish(s, 'POST', '/redfish/v1/Systems/%s/Boot/Certificates' % SYSTEM, {'CertificateString': pem, 'CertificateType': 'PEM'})
    if status != 201:
        rf.die('Boot.Certificates refused the root: %d' % status)
    print('enroll-root: boot root %s… added to Boot.Certificates' % want[:12])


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


def staff_install(s, label):
    """Create one staff DeviceInstallation in the admitted shape and return
    its name."""
    c = config(s)
    who = json.loads(provider(s, 'auth', 'whoami', '-o', 'json').stdout)['status']['userInfo']['username']
    uid = json.loads(provider(s, 'get', 'device', DEVICE, '-o', 'json').stdout)['metadata']['uid']
    body = {'apiVersion': 'fleet.datumapis.com/v1alpha1', 'kind': 'DeviceInstallation',
            'metadata': {'generateName': DEVICE + '-install-', 'namespace': PROVIDER_NS, 'labels': {'fleet.datumapis.com/device-uid': uid}},
            'spec': {'creator': {'username': who}, 'deviceRef': {'name': DEVICE}, 'authority': {'serviceRequest': {'reason': 'https-install acceptance: ' + label}},
                     'image': {'name': 'fleet-installer', 'digest': c['installerDigest'], 'firmwareModes': ['UEFI'],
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
    return {'name': o['metadata']['name'], 'phase': st.get('phase'), 'reason': st.get('reason'),
            'firstBoot': {k: first.get(k) for k in ('systemUUID', 'rootDiskSerial', 'imageDigest', 'bootMode')}}


def install(s):
    name = staff_install(s, 'positive')
    o = await_end(s, name, 75 * 60)
    rf.write(lab(s) / 'install.json', summary(o))
    print('install: %s ended %s (%s)' % (name, o['status'].get('phase'), o['status'].get('reason')))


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
    if any(e.get('resetType') != 'On' for e in resets(entries)):
        problems.append('a reset other than On was sent')
    store, _ = harness.site_store(s)
    if store is None or store.get('kept', {}).get('httpsinstall', 0):
        problems.append('the site store still holds a window record, or could not be read')
    op = [o for o in rf.installs(s) if o['steps']]
    if op and len(op[-1]['steps']) > 8:
        problems.append('more than 8 journaled steps')
    rf.write(lab(s) / 'verify.json', {'problems': problems, 'disks': now, 'patches': len(patches), 'powerOns': len(ons)})
    if problems:
        rf.die('verify: ' + '; '.join(problems))
    print('verify: Succeeded from the first-boot report on %s; decoy unchanged; override cleared; window record gone' % TARGET['diskSerial'])


def refused(s, label, prepare, undo, sent_nothing=True, disks_unchanged=True, timeout=75 * 60):
    """Run one negative: prepare the fault, create the install, require
    Failed, then check what reached the BMC and the disks. Only the BMC
    requests between the fault and the install's end count, so the fault's
    own setup and undo are not taken for the worker's."""
    before = disks(s)
    prepare()
    mark = len(rf.audit(s))
    try:
        o = await_end(s, staff_install(s, label), timeout)
        entries = rf.audit(s)[mark:]
    finally:
        undo()
    out = dict(summary(o), patches=len(boot_mutations(entries)), resets=[e.get('resetType') for e in resets(entries)])
    rf.write(lab(s) / ('%s.json' % label), out)
    if o['status'].get('phase') != 'Failed':
        rf.die('%s: %s, not Failed' % (label, o['status'].get('phase')))
    if sent_nothing and (out['patches'] or out['resets']):
        rf.die('%s: the worker sent %d boot PATCHes and resets %s' % (label, out['patches'], out['resets']))
    if disks_unchanged and disks(s) != before:
        rf.die('%s: a lab disk changed' % label)
    print('%s: Failed (%s); %d boot PATCHes, resets %s' % (label, o['status'].get('reason'), out['patches'], out['resets']))


def neg_already_on(s):
    refused(s, 'neg-already-on', lambda: reset(s, 'On'), lambda: reset(s, 'ForceOff'))


def neg_not_enrolled(s):
    members = certificates(s)
    refused(s, 'neg-not-enrolled', lambda: [redfish(s, 'DELETE', m) for m in members], lambda: enroll_root(s))


def neg_firmware_trust(s):
    refused(s, 'neg-firmware-trust', lambda: rf.bmc(s, 'python3', '/opt/fleet-lab/fleet_lab_adapter.py', 'fault', 'withhold-cacerts', SYSTEM),
            lambda: reset(s, 'ForceOff'), sent_nothing=False)


def neg_wrong_uuid(s):
    refused(s, 'neg-wrong-uuid', lambda: rf.bmc(s, 'python3', '/opt/fleet-lab/fleet_lab_adapter.py', 'fault', 'smbios-uuid', SYSTEM, '00000000-0000-4000-8000-00000000f1ee'),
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


def neg_site_restart(s):
    before, mark, earlier = disks(s), len(rf.audit(s)), fences(s)
    name = staff_install(s, 'neg-site-restart')
    await_step(s, 'install-power-on', earlier)
    restart_site(s)
    o = await_end(s, name, 75 * 60)
    entries = rf.audit(s)[mark:]
    arms = [e for e in boot_mutations(entries) if (e.get('boot') or {}).get('BootSourceOverrideTarget') == 'UefiHttp']
    rf.write(lab(s) / 'neg-site-restart.json', dict(summary(o), arms=len(arms)))
    if o['status'].get('phase') == 'Succeeded' or len(arms) != 1:
        rf.die('neg-site-restart: %s with %d arms; the rerun must be unproven with one arm' % (o['status'].get('phase'), len(arms)))
    print('neg-site-restart: %s (%s); one arm; target %s' % (o['status'].get('phase'), o['status'].get('reason'), 'written once' if disks(s)['target'] != before['target'] else 'unwritten'))
    reset(s, 'ForceOff')


def neg_endpoint_restart(s):
    earlier = fences(s)
    name = staff_install(s, 'neg-endpoint-restart')
    await_step(s, 'install-power-on', earlier)
    subprocess.run(['bash', 'hack/https-install-lab/endpoint.sh', 'restart', str(s)], check=True, timeout=300)
    o = await_end(s, name, 75 * 60)
    rf.write(lab(s) / 'neg-endpoint-restart.json', summary(o))
    if o['status'].get('phase') != 'Failed':
        rf.die('neg-endpoint-restart: %s, not Failed' % o['status'].get('phase'))
    print('neg-endpoint-restart: Failed (%s)' % o['status'].get('reason'))
    reset(s, 'ForceOff')


NEGATIVES = ('neg-already-on', 'neg-not-enrolled', 'neg-firmware-trust', 'neg-wrong-uuid', 'neg-site-restart', 'neg-endpoint-restart')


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
        if got['phase'] == 'Succeeded' or (label != 'neg-site-restart' and got['phase'] != 'Failed'):
            rf.die('%s ended %s' % (label, got['phase']))
        negatives[label] = {k: got.get(k) for k in ('phase', 'reason', 'patches', 'resets', 'arms')}
    steps = timeline(s, positive['name'])
    record = {'observedAt': rf.now(), 'device': DEVICE, 'positive': {k: positive[k] for k in ('phase', 'reason', 'firstBoot')}, 'timeline': steps, 'negatives': negatives}
    rf.write(s / 'evidence' / 'https-install.json', record)
    rf.write(s / 'evidence' / 'summary.json', {
        'schemaVersion': 3, 'acceptance': 'evidence-verified', 'suite': 'https-install', 'observedAt': rf.now(), 'prefix': (s / 'prefix').read_text().strip(),
        'qualification': {'nativeMiloProjectAPIs': True, 'siteProcessExecution': True, 'redfish': 'DMTF Redfish Interface Emulator 1.2.2 + lab-only adapter',
                          'uefiHttpsBoot': True, 'firstBootReport': True, 'physicalHardware': False, 'physicalBMC': False,
                          'vendorRedfishQualified': False, 'productionAuthority': False},
        'scenarios': {'httpsInstall': 'https-install.json'}})
    for m in steps:
        print('evidence: %-18s +%6.1fs' % (m['step'], m['secondsFromWindowOpen']))
    print('evidence: positive Succeeded; %s' % ', '.join('%s %s' % (k, v['phase']) for k, v in negatives.items()))


STEPS = {'bridge': bridge, 'preflight': preflight, 'enroll-root': enroll_root, 'baseline': baseline, 'install': install, 'verify': verify,
         'neg-already-on': neg_already_on, 'neg-not-enrolled': neg_not_enrolled, 'neg-firmware-trust': neg_firmware_trust,
         'neg-wrong-uuid': neg_wrong_uuid, 'neg-site-restart': neg_site_restart, 'neg-endpoint-restart': neg_endpoint_restart,
         'evidence': evidence}


def main():
    if len(sys.argv) != 3 or sys.argv[1] not in STEPS:
        raise SystemExit('usage: https_install_steps.py {%s} STATE' % ','.join(STEPS))
    os.umask(0o077)
    STEPS[sys.argv[1]](pathlib.Path(sys.argv[2]))


if __name__ == '__main__':
    main()
