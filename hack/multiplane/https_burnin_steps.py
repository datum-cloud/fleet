#!/usr/bin/env python3
"""HTTPS burn-in acceptance steps (hack/multiplane/acceptance-https-burnin.sh).

A plan author writes one HTTPSBootBurnIn plan and an operator creates staff
DeviceCommissionings for lab target A, both with the commissioning-request
tool. Every observation goes through the provider API, the lab BMC's Redfish
API and audit, the lab disks' digests, the boot endpoint's log and the site
store. Evidence records phases, reasons, step names, digests and counts,
never a token, capability, credential or request body.

  bridge             the lab network is up, so the endpoint can bind its address
  preflight          every piece the run needs is present, or exit 3 naming
                     each missing one; nothing is changed
  plan               the tool refuses a 31 minute and a 59 second burn-in
                     and the API refuses a 31 minute plan; then the plan
                     author creates the one minute plan the tool prints
  baseline           target A Off, override Disabled, both disks hashed
  unprepared         the baseline, then the server as a person would hand it
                     over: no boot root enrolled, a BMC that takes a boot
                     certificate only with an AMI owner GUID, and power On
  burnin             create one staff DeviceCommissioning and wait for it to
                     end; record its phase, reason and evidence
  verify             Succeeded with a Passed verdict from target A's own
                     address for the plan's image, every CPU and at least the
                     plan's memory floor; the worker enrolled the root and
                     powered the server off itself; the server is Off, the
                     boot override cleared, both disks unchanged, the window
                     closed, no window record left, and the Device's
                     MachineCapacity is Prepared
  Each negative must end for its own cause (CAUSES), not only without a pass.
  Each starts from a server that is off and holds the boot root.
  neg-secure-boot      Secure Boot on: refused before anything is sent
  neg-wrong-uuid       the guest's SMBIOS UUID differs: the image refuses
                       to run, so Failed with the outcome unknown, no
                       verdict, and capacity not Prepared
  neg-other-image      the endpoint serves another burn-in image than the
                       plan pins: refused before anything reaches the server
  endpoint-restart     the endpoint restarted once the image reported
                       running: the new process loads the window from the
                       cell's API, and the run passes on the image's own
                       report
  neg-site-restart     the site process restarted while the image ran, more
                       than two minutes after admission: the new process finds the window, powers
                       the server off and ends Failed, outcome unknown
  neg-suspended        the VM suspended once the image reported running, a
                       hang: Failed with the outcome unknown, no verdict
  neg-forged-report    a passed report for the open window from the site
                       runtime's address while the image runs: the endpoint
                       answers 404, as for any path it does not serve that
                       source, and the run passes on the image's own report
  After a negative with an unknown outcome the capacity is not Prepared, and
  after endpoint-restart and neg-forged-report it is Prepared again.

A workload that fails its memory check is not run here: the production image
has no knob that makes it fail, by design. internal/burnin and the worker's
unit tests own that verdict.

Written against the contract (docs/development/https-burnin-contract.md);
docs/operations/https-burnin.md says what ran.
"""
import json
import os
import pathlib
import subprocess
import sys
import time

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
import harness  # noqa: E402
import https_install_steps as hi  # noqa: E402  (lab BMC, disk and endpoint helpers)
import redfish_steps as rf  # noqa: E402

PROVIDER_NS, DEVICE, SYSTEM, TARGET, BRIDGE = hi.PROVIDER_NS, hi.DEVICE, hi.SYSTEM, hi.TARGET, hi.BRIDGE
PLAN = 'https-burnin-plan-v1'
CAPACITY = 'local-capacity'
METHOD = 'HTTPSBootBurnIn'
TERMINAL = ('Succeeded', 'Failed')
NOT_RUNNABLE = 3
# The plan's inspection is what the lab BMC reports for target A, as the
# Redfish suite's plan has it. The floors follow from it: every core, and a
# quarter of the memory (custody.HTTPSBurnInFloors).
CORES, MEMORY = 2, '2Gi'
MIN_TESTED_BYTES = (2 << 30) // 4
# The lab's UEFI targets are sized for an install, larger than the BMC
# reports. Each burn-in boot gets the memory the BMC reports, so the image
# tests the share of the plan's memory a real server would.
MEMORY_MIB = 2048
DURATION_SECONDS = 60
# The steps of a burn-in that prepared the server itself, in order.
STEPS = ['netburnin-window', 'netburnin-enroll-root', 'netburnin-power-off', 'netburnin-arm', 'netburnin-power-on', 'netburnin-restore',
         'netburnin-verdict', 'netburnin-final-off', 'netburnin-close']


def lab(s):
    return hi.lab(s)


def config(s):
    return hi.config(s)


def tool(s, *args):
    """Run the commissioning-request tool the run built. Returns the
    completed process; the tool prints an object or an error, never both."""
    return subprocess.run([str(lab(s) / 'commissioning-request'), *args], text=True, capture_output=True, timeout=60)


def staff(s, who, *args, check=True, input=None):
    """kubectl as one of the provider project's people."""
    r = subprocess.run(['kubectl', '--kubeconfig', str(s / 'provider' / (who + '-project.json')), '--request-timeout=30s', '-n', PROVIDER_NS, *args],
                       text=True, capture_output=True, input=input, timeout=60)
    if check and r.returncode:
        rf.die('%s %s failed: %s' % (who, ' '.join(args[:2]), r.stderr.strip()[-300:]))
    return r


def username(s, who):
    return json.loads(staff(s, who, 'auth', 'whoami', '-o', 'json').stdout)['status']['userInfo']['username']


def preflight(s):
    """Each piece this run needs, checked without changing anything."""
    missing = []

    def need(ok, what):
        if not ok:
            missing.append(what)
    need((lab(s) / 'inputs.json').exists(), 'inputs.json (burn-in digests and the boot root)')
    need(os.access(lab(s) / 'commissioning-request', os.X_OK), 'the commissioning-request tool (https-install-prepare.sh)')
    if (s / 'cell-admin.yaml').exists():
        deploy = rf.kubectl(s, '-n', rf.SITE, 'get', 'deploy', 'fleet-site', '-o', 'json', check=False)
        spec = json.loads(deploy.stdout) if deploy.returncode == 0 else {}
        containers = spec.get('spec', {}).get('template', {}).get('spec', {}).get('containers', [])
        sources = [e.get('configMapRef', {}).get('name') for c in containers for e in c.get('envFrom', [])]
        env = {e.get('name'): e.get('value') for c in containers if c.get('name') == 'site' for e in c.get('env', [])}
        need(env.get('FLEET_SITE_PROVIDER') == 'hardware', 'the cell site in hardware mode (config/multiplane overlay)')
        need('fleet-site-https-boot' in sources, 'the cell site taking its HTTPS boot settings from the fleet-site-https-boot ConfigMap')
        need(not [name for name in env if 'BURNIN' in name.upper()], 'a site with no burn-in setting of its own')
        need(rf.bmc(s, 'printenv', 'FLEET_LAB_FIRMWARE', check=False).stdout.strip() == 'uefi', 'the lab BMC built and run with FLEET_LAB_FIRMWARE=uefi')
        need(rf.runtime(s, 'sh', '-c', 'command -v curl && command -v virsh', check=False).returncode == 0, 'curl and virsh in the site runtime')
        for path in (TARGET['uefiDisk'], TARGET['decoyDisk']):
            need(rf.runtime(s, 'test', '-f', path, check=False).returncode == 0, 'lab disk ' + path + ' (hack/https-install-lab/prepare-disks.sh)')
        digest = config(s)['burnInDigest'] if (lab(s) / 'inputs.json').exists() else None
        serving = [e for e in hi.events(hi.endpoint_lines(s)) if e['event'] == 'serving']
        need(bool(serving) and serving[-1].get('burnInSHA256SUMS') == digest, 'a boot endpoint serving the burn-in image (hack/https-install-lab/endpoint.sh)')
        need(staff(s, 'plan-author', 'auth', 'can-i', 'create', 'devicecommissioningplans', check=False).stdout.strip() == 'yes',
             'a plan author who may create a DeviceCommissioningPlan')
        need(staff(s, 'operator', 'auth', 'can-i', 'create', 'devicecommissionings', check=False).stdout.strip() == 'yes',
             'an operator who may create a DeviceCommissioning')
        need(staff(s, 'capacity-operator', 'get', 'machinecapacity', CAPACITY, check=False).returncode == 0, 'MachineCapacity ' + CAPACITY)
    else:
        need(False, 'a running multiplane topology (cell-admin.yaml in the state directory)')
    rf.write(lab(s) / 'burnin-preflight.json', {'missing': missing})
    if missing:
        print('https-burnin: not runnable; missing:\n  - ' + '\n  - '.join(missing))
        sys.exit(NOT_RUNNABLE)
    print('https-burnin preflight: every piece is present; the site has no burn-in setting of its own')


def plan_args(s, duration, digest=None, name=PLAN):
    return ['burnin-plan', '--name', name, '--namespace', PROVIDER_NS, '--username', username(s, 'plan-author'),
            '--select', 'fleet.datumapis.com/hardware-model=synthetic', '--image-digest', digest or config(s)['burnInDigest'], '--duration', duration,
            '--cores', str(CORES), '--memory', MEMORY, '--disks', '1', '--min-disk', '1Gi', '--interfaces', '1']


def plan(s):
    """The duration bounds, at the tool and at the API, then the plan."""
    for duration in ('31m', '59s'):
        r = tool(s, *plan_args(s, duration))
        if r.returncode == 0 or r.stdout.strip():
            rf.die('plan: the tool printed a plan with a %s burn-in' % duration)
    r = tool(s, *plan_args(s, '1m'))
    if r.returncode:
        rf.die('plan: the tool refused the one minute plan: ' + r.stderr.strip()[-300:])
    body = json.loads(r.stdout)
    long = json.loads(r.stdout)
    long['metadata']['name'] = PLAN + '-long'
    long['spec']['content']['burnIn']['duration'] = '31m0s'
    refused = staff(s, 'plan-author', 'create', '-f', '-', input=json.dumps(long), check=False)
    if refused.returncode == 0 or '1 minute to 30 minutes' not in refused.stderr:
        rf.die('plan: the API took a 31 minute HTTPSBootBurnIn plan, or refused it for another cause: ' + refused.stderr.strip()[-300:])
    staff(s, 'plan-author', 'create', '-f', '-', input=r.stdout)
    rf.write(lab(s) / 'plan.json', {'name': PLAN, 'content': body['spec']['content'], 'apiRefused31m': refused.stderr.strip()[-200:]})
    print('plan: the tool refused 31m and 59s, the API refused a 31m plan, and the plan author created %s: %s for %s' % (
        PLAN, body['spec']['content']['burnIn']['method'], body['spec']['content']['burnIn']['duration']))


def commission(s, label, plan_name=PLAN):
    """Create one staff DeviceCommissioning the tool prints from the stored
    plan and Device, and return its name."""
    files = {}
    for kind, name in (('devicecommissioningplan', plan_name), ('device', DEVICE)):
        files[kind] = lab(s) / (kind + '.json')
        files[kind].write_text(staff(s, 'operator', 'get', kind, name, '-o', 'json').stdout)
    r = tool(s, 'commission', '--plan', str(files['devicecommissioningplan']), '--device', str(files['device']), '--username', username(s, 'operator'),
             '--reason', 'https-burnin acceptance: ' + label)
    if r.returncode:
        rf.die('%s: the tool refused the commissioning: %s' % (label, r.stderr.strip()[-300:]))
    hi.fault(s, 'memory-mib', SYSTEM, str(MEMORY_MIB))
    return json.loads(staff(s, 'operator', 'create', '-o', 'json', '-f', '-', input=r.stdout).stdout)['metadata']['name']


def await_end(s, name, timeout):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        o = json.loads(staff(s, 'operator', 'get', 'devicecommissioning', name, '-o', 'json').stdout)
        if o.get('status', {}).get('phase') in TERMINAL:
            return o
        time.sleep(10)
    rf.die('%s did not end within %ds' % (name, timeout))


def summary(o):
    st = o.get('status', {})
    ev = st.get('evidence') or {}
    burn = ev.get('burnIn') or {}
    boot = burn.get('httpsBoot') or {}
    return {'name': o['metadata']['name'], 'phase': st.get('phase'), 'reason': st.get('reason'), 'message': st.get('message'),
            'admittedAt': st.get('admittedAt'), 'finishedAt': st.get('finishedAt'),
            'result': ev.get('result'), 'failedPhase': ev.get('failedPhase'), 'mismatches': ev.get('mismatches') or [],
            'steps': [e.get('name', '').split()[0] for e in ev.get('steps') or []],
            'burnIn': {'method': burn.get('method'), 'workloadDigest': burn.get('workloadDigest'), 'result': burn.get('result'), 'redfishOff': burn.get('redfishOff'),
                       'startedAt': burn.get('startedAt'), 'completedAt': burn.get('completedAt'), 'report': burn.get('report'),
                       'restored': boot.get('restored'), 'sourceAddress': boot.get('sourceAddress'), 'powerAfter': boot.get('powerAfter')} if burn else None}


def prepared(s):
    """The Prepared condition of the Device's MachineCapacity."""
    capacity = json.loads(staff(s, 'capacity-operator', 'get', 'machinecapacity', CAPACITY, '-o', 'json').stdout)
    for condition in capacity.get('status', {}).get('conditions') or []:
        if condition.get('type') == 'Prepared':
            return {'status': condition.get('status'), 'reason': condition.get('reason'), 'message': condition.get('message')}
    return {'status': None, 'reason': None, 'message': None}


def await_prepared(s, status, reason, timeout=300):
    deadline = time.monotonic() + timeout
    got = prepared(s)
    while time.monotonic() < deadline and (got['status'], got['reason']) != (status, reason):
        time.sleep(5)
        got = prepared(s)
    return got


def burnin_events(lines, name):
    return [e for e in hi.events(lines) if e.get('event') == name]


def window_state(s, lines):
    """What the server, the endpoint and the site store hold at a run's end."""
    doc = hi.system(s)
    boot = doc['Boot']
    opened, left = hi.window_events(lines)
    store, _ = harness.site_store(s)
    return {'powerState': doc['PowerState'],
            'overrideCleared': boot['BootSourceOverrideEnabled'] == 'Disabled' and boot['BootSourceOverrideTarget'] in ('None', '') and boot.get('HttpBootUri') in (None, ''),
            'windowsOpened': opened, 'windowsLeftOpen': left,
            'windowRecords': None if store is None else store.get('kept', {}).get('httpsburnin', 0)}


def observed(s, o, mark, log_mark, before):
    """One run's recorded outcome: the operation, what reached the BMC and
    the endpoint since the marks, and the server's state now."""
    entries = rf.audit(s)[mark:]
    lines = hi.endpoint_lines(s)[log_mark:]
    now = hi.disks(s)
    arms = [e for e in hi.boot_mutations(entries) if (e.get('boot') or {}).get('BootSourceOverrideTarget') == 'UefiHttp']
    reports = [{'outcome': e.get('outcome'), 'source': e.get('source')} for e in burnin_events(lines, 'burnin-report')]
    return dict(summary(o), patches=len(hi.boot_mutations(entries)), arms=len(arms), resets=[e.get('resetType') for e in hi.resets(entries)],
                enrollments=hi.enrollments(entries), disksUnchanged=now == before, rootEnrolled=hi.root_enrolled(s),
                loaderRequests=sum(r in hi.LOADER_ROUTES for r in hi.routes(lines)), pins=[e.get('source') for e in burnin_events(lines, 'window-pinned')],
                statuses=[e.get('state') for e in burnin_events(lines, 'burnin-status')], reports=reports, **window_state(s, lines))


def burnin(s):
    base = json.loads((lab(s) / 'baseline.json').read_text())
    log_mark = len(hi.endpoint_lines(s))
    o = await_end(s, commission(s, 'positive'), 60 * 60)
    out = observed(s, o, base['auditLength'], log_mark, base['disks'])
    rf.write(lab(s) / 'burnin.json', out)
    print('burnin: %s ended %s (%s); verdict %s' % (out['name'], out['phase'], out['reason'], (out['burnIn'] or {}).get('result')))


def pass_problems(got, c):
    """Why a recorded run is not a pass the image itself proved on target A."""
    problems = []
    burn = got.get('burnIn') or {}
    report = burn.get('report') or {}
    if got.get('phase') != 'Succeeded' or got.get('result') != 'Passed' or burn.get('result') != 'Passed':
        problems.append('phase %s (%s), result %s, burn-in %s: not a pass' % (got.get('phase'), got.get('reason'), got.get('result'), burn.get('result')))
    if burn.get('method') != METHOD or burn.get('workloadDigest') != c['burnInDigest']:
        problems.append('the evidence does not name the %s method and the plan\'s image' % METHOD)
    if report.get('systemUUID') != TARGET['uuid'] or report.get('sourceAddress') != TARGET['ip'] or burn.get('sourceAddress') != TARGET['ip']:
        problems.append('the verdict is not target A\'s, from target A\'s address: %s from %s' % (report.get('systemUUID'), report.get('sourceAddress')))
    if report.get('cpus') != CORES or (report.get('testedBytes') or 0) < MIN_TESTED_BYTES or (report.get('passes') or 0) < 1 or report.get('code'):
        problems.append('the verdict covers %s CPUs, %s bytes and %s passes, not %d CPUs, at least %d bytes and one pass' % (
            report.get('cpus'), report.get('testedBytes'), report.get('passes'), CORES, MIN_TESTED_BYTES))
    if not burn.get('startedAt') or not burn.get('completedAt') or (hi.stamp(burn['completedAt']) - hi.stamp(burn['startedAt'])).total_seconds() < DURATION_SECONDS:
        problems.append('the run did not last the plan\'s %d seconds' % DURATION_SECONDS)
    if not burn.get('redfishOff') or not burn.get('restored') or got.get('powerState') != 'Off' or not got.get('overrideCleared'):
        problems.append('the server is not off with its boot override restored: power %s, override cleared %s' % (got.get('powerState'), got.get('overrideCleared')))
    if not got.get('disksUnchanged'):
        problems.append('a lab disk changed')
    if got.get('pins') != [TARGET['ip']] or got.get('windowsOpened') != 1 or got.get('windowsLeftOpen') != 0 or got.get('windowRecords') != 0:
        problems.append('the window was not pinned once to target A, closed and forgotten: pins %s, opened %s, left open %s, records %s' % (
            got.get('pins'), got.get('windowsOpened'), got.get('windowsLeftOpen'), got.get('windowRecords')))
    accepted = [r for r in got.get('reports') or [] if r.get('outcome') == 'accepted']
    if len(accepted) != 1 or accepted[0].get('source') != TARGET['ip']:
        problems.append('the endpoint did not accept exactly one report, from target A: %s' % (got.get('reports'),))
    if got.get('arms') != 1 or got.get('patches') != 2:
        problems.append('%s arms and %s boot PATCHes, not 1 and 2' % (got.get('arms'), got.get('patches')))
    return problems


def prepare_problems(got):
    """Why the positive run does not show the worker preparing the server
    itself, from power on and with no root enrolled."""
    problems = []
    if got.get('steps') != STEPS:
        problems.append('the evidence steps are %s, not %s' % (got.get('steps'), STEPS))
    if got.get('enrollments') != ['refused:owner-guid-missing', 'added:owner-guid']:
        problems.append('Boot.Certificates took %s, not one refused enrollment and one with the owner GUID' % (got.get('enrollments'),))
    if got.get('resets') not in (['ForceOff', 'On'], ['ForceOff', 'On', 'ForceOff']):
        problems.append('resets %s, not one power-off, one power-on and at most one final power-off' % (got.get('resets'),))
    if not got.get('rootEnrolled'):
        problems.append('the boot root is not in Boot.Certificates after the burn-in')
    return problems


def verify(s):
    got = json.loads((lab(s) / 'burnin.json').read_text())
    problems = pass_problems(got, config(s)) + prepare_problems(got)
    store, _ = harness.site_store(s)
    journaled = harness.commissionings(store)
    if not journaled or len(journaled[-1]['steps']) > 10:
        problems.append('the site journaled no commissioning, or more than 10 steps')
    capacity = await_prepared(s, 'True', 'Commissioned')
    if (capacity['status'], capacity['reason']) != ('True', 'Commissioned'):
        problems.append('MachineCapacity %s is not Prepared: %s' % (CAPACITY, capacity))
    rf.write(lab(s) / 'verify.json', {'problems': problems, 'prepared': capacity})
    if problems:
        rf.die('verify: ' + '; '.join(problems))
    hi.fault(s, 'clear')
    report = got['burnIn']['report']
    print('verify: Passed from target A\'s own report: %d CPUs, %d bytes, %d passes; server Off, override cleared, both disks unchanged, window closed' % (
        report['cpus'], report['testedBytes'], report['passes']))
    print('verify: the worker enrolled the boot root and powered the server off itself; MachineCapacity %s is Prepared (%s)' % (CAPACITY, capacity['reason']))


# Each negative's own cause. A refusal and an unknown outcome end the
# operation Failed with a reason and a message that begins as given
# (internal/site/redfishwork/httpsburnin.go). The lab cannot make hardware
# fail, so no negative ends with a failed verdict.
SENT_NOTHING = (('enrollments', []), ('resets', []), ('patches', 0), ('loaderRequests', 0), ('disksUnchanged', True), ('windowsLeftOpen', 0), ('windowRecords', 0))
ENDED_OFF = (('arms', 1), ('powerState', 'Off'), ('overrideCleared', True), ('disksUnchanged', True), ('windowsLeftOpen', 0), ('windowRecords', 0), ('enrollments', []))
NOT_PREPARED = {'status': 'False', 'reason': 'CommissioningFailed'}
# neg-site-restart stops the site once the run has begun: later than START_BY
# seconds after admission, at RESTART_AFTER. The next site process finds the
# begun record and no journal, so it recovers the run and never runs it again.
START_BY, RESTART_AFTER = 120, 135
CAUSES = {
    'neg-secure-boot': {'phase': 'Failed', 'reason': 'TargetUnsupported', 'message': 'Secure Boot is on; firmware would refuse the unsigned loader.',
                        'state': SENT_NOTHING + (('windowsOpened', 0), ('powerState', 'On'), ('rootEnrolled', False)), 'prepared': NOT_PREPARED},
    'neg-wrong-uuid': {'phase': 'Failed', 'reason': 'StepFailed', 'message': 'the burn-in image did not run the burn-in (wrong-server)',
                       'state': ENDED_OFF, 'prepared': NOT_PREPARED},
    'neg-other-image': {'phase': 'Failed', 'reason': 'MediaWindowRefused', 'message': "the site's boot endpoint serves another burn-in image than the plan pins",
                        'state': SENT_NOTHING + (('windowsOpened', 0), ('powerState', 'Off')), 'prepared': NOT_PREPARED},
    # Not a negative: a restarted endpoint loads the window it held from the
    # cell's API, so the run ends as one that was not interrupted.
    'endpoint-restart': {'phase': 'Succeeded', 'result': 'Passed', 'prepared': {'status': 'True', 'reason': 'Commissioned'}, 'faulted': True,
                         'state': (('endpointStarts', 1), ('windowsOpened', 1), ('windowsLeftOpen', 0))},
    'neg-site-restart': {'phase': 'Failed', 'reason': 'StepFailed', 'message': "the boot endpoint already holds this operation's burn-in window",
                         'state': ENDED_OFF, 'prepared': NOT_PREPARED, 'faulted': True, 'faultAfterAdmission': START_BY},
    'neg-suspended': {'phase': 'Failed', 'reason': 'StepFailed', 'message': 'the burn-in image stopped reporting and sent no verdict',
                      'state': ENDED_OFF, 'prepared': NOT_PREPARED, 'faulted': True},
    'neg-forged-report': {'phase': 'Succeeded', 'result': 'Passed', 'prepared': {'status': 'True', 'reason': 'Commissioned'}, 'faulted': True},
}
NEGATIVES = tuple(CAUSES)


def cause_problem(label, record, c=None):
    """Why a negative's recorded outcome does not prove its own cause, or
    None when it does."""
    want = CAUSES[label]
    burn = record.get('burnIn') or {}
    message = record.get('message') or ''
    if record.get('phase') != want['phase']:
        return '%s ended %s (%s), not %s' % (label, record.get('phase'), record.get('reason'), want['phase'])
    if want['phase'] == 'Failed':
        if record.get('reason') != want['reason']:
            return '%s failed with reason %s, not %s' % (label, record.get('reason'), want['reason'])
        if not message.startswith(want['message']):
            return '%s failed for another cause: %r' % (label, message)
        # No verdict of any kind: an unknown outcome is never a pass or a
        # failed burn-in.
        if record.get('result') or burn:
            return '%s carries a verdict: result %s, burn-in %s' % (label, record.get('result'), burn.get('result'))
    else:
        problems = pass_problems(record, c or {'burnInDigest': burn.get('workloadDigest')})
        if problems:
            return '%s: %s' % (label, '; '.join(problems))
        if any(r.get('source') != TARGET['ip'] for r in record.get('reports') or []):
            return '%s: the window took a report from another source than target A: %s' % (label, record.get('reports'))
    if label == 'neg-forged-report':
        # The endpoint takes a report only from the window's pinned source.
        # Any other source gets the 404 of an unknown path, and the window
        # records no report for it.
        forged = record.get('forged') or {}
        if forged.get('status') != '404':
            return '%s: the forged report was answered %s, not 404' % (label, forged.get('status'))
        if forged.get('routes') != ['other']:
            return '%s: the endpoint recorded the site runtime\'s request as %s, not as one unknown path' % (label, forged.get('routes'))
    for key, value in want.get('state', ()):
        if record.get(key) != value:
            return '%s: %s is %r, not %r' % (label, key, record.get(key), value)
    if want.get('faulted') and (not record.get('faultAt') or 'running' not in (record.get('statusesAtFault') or [])):
        return '%s: the fault did not strike after the image reported running' % label
    if 'faultAfterAdmission' in want:
        after = (hi.stamp(record['faultAt']) - hi.stamp(record['admittedAt'])).total_seconds() if record.get('faultAt') and record.get('admittedAt') else None
        if after is None or after <= want['faultAfterAdmission']:
            return '%s: the fault struck %s seconds after admission, not more than %d' % (label, after, want['faultAfterAdmission'])
    if 'prepared' in want and {k: (record.get('prepared') or {}).get(k) for k in ('status', 'reason')} != want['prepared']:
        return '%s: MachineCapacity Prepared is %s, not %s' % (label, record.get('prepared'), want['prepared'])
    return None


def await_running(s, log_mark, timeout=30 * 60):
    """Wait until the image posted running after the mark: the workload has
    started and the endpoint has taken its first heartbeat."""
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        states = [e.get('state') for e in burnin_events(hi.endpoint_lines(s)[log_mark:], 'burnin-status')]
        if 'running' in states:
            return states
        time.sleep(2)
    rf.die('the burn-in image did not report running within %ds' % timeout)


def negative(s, label, prepare=None, fault=None, undo=None, plan_name=PLAN):
    """Run one negative: prepare the fault, create the commissioning, strike
    fault once the image reports running, wait for the end and require the
    negative's own cause. Only what reached the BMC and the endpoint after
    the preparation counts."""
    before = hi.disks(s)
    if prepare:
        prepare()
    mark, log_mark = len(rf.audit(s)), len(hi.endpoint_lines(s))
    extra = {}
    try:
        name = commission(s, label, plan_name)
        if fault:
            extra['statusesAtFault'] = await_running(s, log_mark)
            extra['faultAt'] = rf.now()
            extra.update(fault(log_mark, name) or {})
        o = await_end(s, name, 60 * 60)
        out = dict(observed(s, o, mark, log_mark, before), **extra)
    finally:
        if undo:
            undo()
    if 'prepared' in CAUSES[label]:
        want = CAUSES[label]['prepared']
        out['prepared'] = await_prepared(s, want['status'], want['reason'])
    rf.write(lab(s) / ('burnin-%s.json' % label), out)
    problem = cause_problem(label, out, config(s))
    if problem:
        rf.die(problem)
    print('%s: %s (%s): %s; verdict %s; power %s; %d boot PATCHes, resets %s; Prepared %s' % (
        label, out['phase'], out['reason'], out['message'] or out['mismatches'], (out['burnIn'] or {}).get('result'), out['powerState'],
        out['patches'], out['resets'], (out.get('prepared') or {}).get('status')))


def neg_secure_boot(s):
    """A refusal before the first write: target A is running, holds no boot
    root and reports Secure Boot on. The undo enrolls the root again."""
    def prepare():
        for member in hi.certificates(s):
            status, _, _ = hi.redfish(s, 'DELETE', member)
            if status not in (200, 204):
                rf.die('Boot.Certificates refused to remove %s: %d' % (member, status))
        hi.fault(s, 'secure-boot', SYSTEM)
        hi.reset(s, 'On')

    def undo():
        hi.fault(s, 'clear')
        hi.reset(s, 'ForceOff')
        status, _, _ = hi.redfish(s, 'POST', hi.CERTIFICATES, {'CertificateString': config(s)['rootPEM'], 'CertificateType': 'PEM'})
        if status != 201 or not hi.root_enrolled(s):
            rf.die('neg-secure-boot: the boot root could not be enrolled again: %d' % status)

    negative(s, 'neg-secure-boot', prepare=prepare, undo=undo)


def neg_wrong_uuid(s):
    negative(s, 'neg-wrong-uuid', prepare=lambda: hi.fault(s, 'smbios-uuid', SYSTEM, '00000000-0000-4000-8000-00000000f1ee'), undo=lambda: hi.fault(s, 'clear'))


def endpoint(s, action, image=None):
    env = dict(os.environ, **({'FLEET_LAB_BURNIN': image} if image else {}))
    subprocess.run(['bash', 'hack/https-install-lab/endpoint.sh', action, str(s)], check=True, timeout=300, env=env, stdout=subprocess.DEVNULL)


def neg_other_image(s):
    """The endpoint serves the same files under another digest, so the plan
    pins an image this endpoint does not serve."""
    negative(s, 'neg-other-image', prepare=lambda: endpoint(s, 'restart', 'burnin-other'), undo=lambda: endpoint(s, 'restart'))


def endpoint_restart(s):
    """The endpoint stops and starts while the image runs. The new process
    holds nothing of its own: it loads the window from the cell's API, takes
    the image's heartbeats and its report, and the run passes."""
    def fault(log_mark, _):
        endpoint(s, 'restart')
        return {'endpointStarts': len([e for e in hi.events(hi.endpoint_lines(s)[log_mark:]) if e.get('event') == 'serving'])}

    negative(s, 'endpoint-restart', fault=fault)


def neg_site_restart(s):
    """The site process stops while the image runs and starts again with an
    empty store, long after the admission. It finds the window on the
    endpoint and undoes the run."""
    def fault(_, name):
        # The guest is frozen so the run cannot end first, and the restart
        # waits until the start window after admission has passed: a site
        # that refused a late start as stale would leave the server on.
        virsh(s, 'suspend', TARGET['domain'])
        o = json.loads(staff(s, 'operator', 'get', 'devicecommissioning', name, '-o', 'json').stdout)
        admitted = hi.stamp(o['status']['admittedAt'])
        wait = RESTART_AFTER - (hi.stamp(rf.now()) - admitted).total_seconds()
        if wait > 0:
            time.sleep(wait)
        at = rf.now()
        hi.restart_site(s)
        return {'faultAt': at}

    negative(s, 'neg-site-restart', fault=fault)


def virsh(s, *args, check=True):
    return rf.runtime(s, 'virsh', '--connect', rf.LIBVIRT, *args, check=check)


def neg_suspended(s):
    """A hang: the guest stops, and with it the image's heartbeats, while the
    BMC still reports the server on."""
    def fault(*_):
        virsh(s, 'suspend', TARGET['domain'])
        return {'domainAtFault': virsh(s, 'domstate', TARGET['domain']).stdout.strip()}

    negative(s, 'neg-suspended', fault=fault)


def neg_forged_report(s):
    """A passed report for the open window, by its real key, from the site
    runtime, which is not the pinned source."""
    def fault(log_mark, _name):
        opened = [e.get('window') for e in burnin_events(hi.endpoint_lines(s)[log_mark:], 'window-opened')]
        if len(opened) != 1 or not opened[0]:
            rf.die('neg-forged-report: the endpoint did not open exactly one window')
        body = json.dumps({'token': 'f' * 64, 'result': 'passed', 'systemUUID': TARGET['uuid'], 'cpus': CORES, 'testedBytes': MIN_TESTED_BYTES * 4, 'passes': 9})
        r = rf.runtime(s, 'curl', '-sS', '-o', '/dev/null', '--max-time', '10', '--cacert', hi.ENDPOINT_ROOT, '-w', '%{http_code}', '-X', 'POST',
                       '-H', 'Content-Type: application/json', '--data', body, 'https://%s/boot/v1/report/%s' % (BRIDGE, opened[0]), check=False)
        time.sleep(2)
        asked = [e['route'] for e in hi.deliveries(hi.endpoint_lines(s)[log_mark:]) if e.get('source') == BRIDGE]
        return {'forged': {'status': r.stdout.strip() if r.returncode == 0 else 'curl exit %d' % r.returncode, 'routes': asked}}

    negative(s, 'neg-forged-report', fault=fault)


def evidence(s):
    """Check every outcome the run recorded and write the allowlisted
    summary that teardown requires."""
    c = config(s)
    positive = json.loads((lab(s) / 'burnin.json').read_text())
    problems = pass_problems(positive, c) + prepare_problems(positive)
    if problems:
        rf.die('the positive burn-in is not a pass: ' + '; '.join(problems))
    keep = ('phase', 'reason', 'message', 'result', 'failedPhase', 'mismatches', 'steps', 'burnIn', 'patches', 'arms', 'resets', 'enrollments', 'disksUnchanged',
            'powerState', 'overrideCleared', 'windowsOpened', 'windowsLeftOpen', 'windowRecords', 'statuses', 'reports', 'statusesAtFault', 'domainAtFault', 'forged', 'endpointStarts', 'prepared')
    negatives = {}
    for label in NEGATIVES:
        path = lab(s) / ('burnin-%s.json' % label)
        if not path.exists():
            rf.die('%s has no recorded outcome' % label)
        got = json.loads(path.read_text())
        problem = cause_problem(label, got, c)
        if problem:
            rf.die(problem)
        negatives[label] = {k: got[k] for k in keep if k in got}
        if got.get('faultAt') and got.get('admittedAt'):
            negatives[label]['faultSecondsAfterAdmission'] = round((hi.stamp(got['faultAt']) - hi.stamp(got['admittedAt'])).total_seconds(), 1)
        negatives[label]['secondsAdmittedToEnded'] = hi.seconds(got)
    checked = json.loads((lab(s) / 'verify.json').read_text())
    record = {'observedAt': rf.now(), 'device': DEVICE, 'plan': json.loads((lab(s) / 'plan.json').read_text()),
              'positive': dict({k: positive.get(k) for k in keep if k in positive}, prepared=checked['prepared'], secondsAdmittedToEnded=hi.seconds(positive)),
              'negatives': negatives, 'notRun': {'workloadFails': 'the production image has no knob that fails the workload; internal/burnin and the worker unit tests cover the verdict'}}
    rf.write(s / 'evidence' / 'https-burnin.json', record)
    rf.write(s / 'evidence' / 'summary.json', {
        'schemaVersion': 3, 'acceptance': 'evidence-verified', 'suite': 'https-burnin', 'observedAt': rf.now(), 'prefix': (s / 'prefix').read_text().strip(),
        'qualification': {'nativeMiloProjectAPIs': True, 'siteProcessExecution': True, 'redfish': 'DMTF Redfish Interface Emulator 1.2.2 + lab-only adapter',
                          'uefiHttpsBoot': True, 'burnInImageVerdict': True, 'machineCapacityPrepared': True, 'physicalHardware': False, 'physicalBMC': False,
                          'vendorRedfishQualified': False, 'productionAuthority': False},
        'scenarios': {'httpsBurnIn': 'https-burnin.json'}})
    for k, v in negatives.items():
        print('evidence: %-22s %s: %s' % (k, v['phase'], v.get('message') or v.get('mismatches') or (v.get('burnIn') or {}).get('result')))
    print('evidence: positive Passed from a powered-on server with no boot root enrolled, and the capacity is Prepared; every negative ended for its own cause')


STEP_FUNCS = {'bridge': hi.bridge, 'preflight': preflight, 'plan': plan, 'baseline': hi.baseline, 'unprepared': hi.unprepared, 'burnin': burnin, 'verify': verify,
              'neg-secure-boot': neg_secure_boot, 'neg-wrong-uuid': neg_wrong_uuid, 'neg-other-image': neg_other_image, 'endpoint-restart': endpoint_restart,
              'neg-site-restart': neg_site_restart, 'neg-suspended': neg_suspended, 'neg-forged-report': neg_forged_report, 'evidence': evidence}


def main():
    if len(sys.argv) != 3 or sys.argv[1] not in STEP_FUNCS:
        raise SystemExit('usage: https_burnin_steps.py {%s} STATE' % ','.join(STEP_FUNCS))
    os.umask(0o077)
    STEP_FUNCS[sys.argv[1]](pathlib.Path(sys.argv[2]))


if __name__ == '__main__':
    main()
