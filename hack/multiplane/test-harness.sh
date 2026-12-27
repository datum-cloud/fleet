#!/bin/sh
# Offline tests for the multi-plane acceptance harness. Uses fake docker, colima
# and go executables; never contacts a container runtime or cluster.
set -eu
root=$(CDPATH='' cd -- "$(dirname "$0")/../.." && pwd)
for f in "$root"/hack/multiplane/*.sh; do bash -n "$f"; done
python3 -m py_compile "$root"/hack/multiplane/*.py
python3 "$root"/hack/multiplane/test-k8s-evidence.py "$root"
python3 "$root"/hack/multiplane/test-scenarios.py "$root"
python3 "$root"/hack/multiplane/test-recovery.py "$root"
python3 "$root"/hack/multiplane/test-redfish.py "$root"
python3 "$root"/hack/multiplane/test-media.py "$root"
python3 "$root"/hack/multiplane/test-interrupt.py "$root"
python3 "$root"/hack/multiplane/test-lock.py "$root"
python3 "$root"/hack/multiplane/test-resume.py "$root"
python3 "$root"/hack/multiplane/test-cleanup.py "$root"
python3 "$root"/hack/multiplane/test-kind-create.py "$root"
python3 "$root"/hack/multiplane/test-snapshot.py "$root"
python3 "$root"/hack/multiplane/test-https-install.py "$root"
python3 "$root"/hack/multiplane/test-https-burnin.py "$root"
bash "$root"/hack/local-vm/test-site-runtime.sh
python3 -m py_compile "$root"/hack/redfish-lab/*.py
exec python3 - "$root" <<'PY'
import json, os, pathlib, re, stat, subprocess, sys, tempfile, time

root = pathlib.Path(sys.argv[1])
harness = root / 'hack/multiplane/harness.py'
failures = []

def check(name, condition, detail=''):
    if not condition:
        failures.append(name + (': ' + detail if detail else ''))

FAKE = r'''#!/usr/bin/env python3
import json, os, sys
tool = os.path.basename(sys.argv[0]); a = sys.argv[1:]
scenario = os.environ.get('FAKE', '')
with open(os.environ['FAKE_TRACE'], 'a') as t: t.write(json.dumps([tool] + a) + '\n')
if tool == 'docker':
    with open(os.environ['FAKE_TRACE'] + '.context', 'a') as t: t.write(os.environ.get('DOCKER_CONTEXT', '') + '\n')
    if a[:2] == ['context', 'inspect']:
        if scenario == 'no-context': sys.exit(1)
        print(os.environ.get('FAKE_ENDPOINT', 'unix:///Users/x/.colima/fleet-acceptance-tcg/docker.sock')); sys.exit(0)
    if a[:1] == ['info']:
        print(json.dumps({'Architecture': os.environ.get('FAKE_ARCH', 'aarch64'), 'MemTotal': 8308948992, 'NCPU': 4})); sys.exit(0)
    if a[:1] == ['ps']:
        if '-a' in a: print('fleet-mp-0000aaaa-vm\texited'); sys.exit(0)
        print('fleet-mp-1234abcd-vm' if scenario == 'busy' else 'unrelated'); sys.exit(0)
    if a[:1] == ['run']:
        print('x86_64'); sys.exit(0)
if tool == 'kubectl' and 'exec' in a and 'deploy/fleet-site' in a:
    if 'store' in a:
        steps = ['prepare-disk', 'installer-network', 'installer-start']
        print(json.dumps({'device': 'fleet-provider/synthetic-device-central-01', 'fence': 3,
              'journal': [{'operation': 'install-op-1', 'fence': 3, 'step': s, 'state': 'Done', 'at': '2026-01-01T00:00:00Z'} for s in steps],
              'records': {}, 'results': []})); sys.exit(0)
# CI mode runs the same read-only host probes on the runner itself (sh -c).
if tool in ('colima', 'sh'):
    if 'kvm' in a[-1]:
        if os.environ.get('FAKE_KVM') == 'absent': sys.exit(1)
        print('present')
    elif 'df' in a[-1]: print('/dev/vdb1 41000000 20000000 %d 50%% /var/lib/docker' % (int(os.environ.get('FAKE_FREE_KB', '20000000'))))
    elif 'inotify' in a[-1]: print(os.environ.get('FAKE_INOTIFY', '1024'))
    sys.exit(0)
sys.exit(0)
'''

with tempfile.TemporaryDirectory() as tmp:
    tmp = pathlib.Path(tmp)
    bin_dir = tmp / 'bin'; bin_dir.mkdir()
    for tool in ('docker', 'colima', 'go', 'kind', 'kubectl', 'helm', 'openssl'):
        p = bin_dir / tool; p.write_text(FAKE.replace('#!/usr/bin/env python3', '#!' + sys.executable)); p.chmod(0o755)
    trace = tmp / 'trace'
    base = dict(os.environ, PATH=str(bin_dir) + os.pathsep + os.environ['PATH'], FAKE_TRACE=str(trace))
    for name in ('FLEET_MULTIPLANE_INOTIFY', 'FLEET_MULTIPLANE_RUNTIME', 'FLEET_MULTIPLANE_DOCKER_CONTEXT', 'FLEET_MULTIPLANE_ARCH',
                 'FLEET_MULTIPLANE_ACCEL', 'FLEET_SITE_PROVIDER', 'GITHUB_ACTIONS', 'RUNNER_ENVIRONMENT', 'DOCKER_CONTEXT'):
        base.pop(name, None)
    # CI-mode host probes go through a fake sh, on PATH only for those runs.
    ci_bin = tmp / 'ci-bin'; ci_bin.mkdir()
    (ci_bin / 'sh').write_text(FAKE.replace('#!/usr/bin/env python3', '#!' + sys.executable)); (ci_bin / 'sh').chmod(0o755)
    ci = {'PATH': str(ci_bin) + os.pathsep + base['PATH'], 'FLEET_MULTIPLANE_RUNTIME': 'ci', 'FLEET_MULTIPLANE_DOCKER_CONTEXT': 'default',
          'FLEET_MULTIPLANE_ARCH': 'amd64', 'FLEET_MULTIPLANE_ACCEL': 'kvm', 'GITHUB_ACTIONS': 'true', 'RUNNER_ENVIRONMENT': 'github-hosted',
          'FAKE_ENDPOINT': 'unix:///var/run/docker.sock', 'FAKE_ARCH': 'x86_64'}

    def run(args, env=None, **kw):
        return subprocess.run([sys.executable, str(harness), *args], text=True, capture_output=True, env=dict(base, **(env or {})), **kw)

    def state():
        d = pathlib.Path(tempfile.mkdtemp(dir=tmp)); d.chmod(0o700); return d

    good_root = tmp / 'good'; (good_root / 'cmd/fleet-multiplane').mkdir(parents=True)
    markers = ['seed', 'commission', 'allocate', 'admit-install', 'install', 'release', 'release-b', 'reuse', 'coordinator', 'image', 'site', 'store', 'boot-denials',
               'admit-install-b', 'tenant-isolation']
    (good_root / 'cmd/fleet-multiplane/main.go').write_text(' '.join('"%s"' % m for m in markers) + ' multiplane.ErrLocationNotServed "redfish-probe" redfish.NewPinnedClient')
    bad_root = tmp / 'bad'; (bad_root / 'cmd/fleet-multiplane').mkdir(parents=True)
    (bad_root / 'cmd/fleet-multiplane/main.go').write_text(' '.join('"%s"' % m for m in markers))

    # Preflight: pass, prerequisite failures (exit 2) and readiness block (exit 3).
    for name, env, rootdir, expected in (
            ('pass', {}, good_root, 0),
            ('no-context', {'FAKE': 'no-context'}, good_root, 2),
            ('concurrent-runtime', {'FAKE': 'busy'}, good_root, 2),
            ('low-disk', {'FAKE_FREE_KB': '1000'}, good_root, 2),
            ('inotify-without-opt-in', {'FAKE_INOTIFY': '128'}, good_root, 2),
            ('missing-location-denial', {}, bad_root, 3)):
        s = state()
        r = run(['preflight', '--state', str(s), '--root', str(rootdir), '--skip-tests'], env)
        check('preflight ' + name, r.returncode == expected, 'exit %s: %s' % (r.returncode, r.stdout[-400:]))
        pre = json.loads((s / 'evidence/preflight.json').read_text())
        check('preflight record ' + name, pre['status'] == {0: 'passed', 2: 'preflight-failed', 3: 'blocked'}[expected])
    s = state()
    r = run(['preflight', '--state', str(s), '--root', str(good_root), '--skip-tests'], {'FAKE_INOTIFY': '128', 'FLEET_MULTIPLANE_INOTIFY': '1024'})
    check('preflight inotify opt-in', r.returncode == 0, r.stdout[-300:])
    calls = [json.loads(l) for l in trace.read_text().splitlines()]
    check('preflight never mutates runtime', not any(c[0] == 'docker' and c[1] in ('rm', 'stop', 'kill', 'network', 'volume', 'system') for c in calls))
    check('preflight never starts colima without --bootstrap', not any(c[0] == 'colima' and 'start' in c for c in calls))
    check('default runtime recorded', pre['runtime'] == {'mode': 'colima', 'dockerContext': 'colima-fleet-acceptance-tcg', 'architecture': 'arm64', 'accelerator': 'tcg'}, str(pre.get('runtime')))

    # Run parameters: CI mode replaces only the Colima-specific probes; every
    # combination it cannot honor fails closed before any resource exists.
    for name, env, expected in (
            ('ci kvm pass', dict(ci), 0),
            ('ci tcg pass', dict(ci, FLEET_MULTIPLANE_ACCEL='tcg'), 0),
            ('ci redfish tcg pass', dict(ci, FLEET_MULTIPLANE_ACCEL='tcg', FLEET_SITE_PROVIDER='redfish'), 0),
            ('ci outside GitHub Actions', dict(ci, GITHUB_ACTIONS=''), 2),
            ('ci on a self-hosted runner', dict(ci, RUNNER_ENVIRONMENT='self-hosted'), 2),
            ('ci against a Colima socket', dict(ci, FAKE_ENDPOINT='unix:///Users/x/.colima/fleet-acceptance-tcg/docker.sock'), 2),
            ('colima against the runner socket', {'FAKE_ENDPOINT': 'unix:///var/run/docker.sock'}, 2),
            ('ci architecture mismatch', dict(ci, FAKE_ARCH='aarch64'), 2),
            ('ci unknown architecture', dict(ci, FLEET_MULTIPLANE_ARCH='riscv64', FLEET_MULTIPLANE_ACCEL='tcg'), 2),
            ('ci without /dev/kvm', dict(ci, FAKE_KVM='absent'), 2),
            ('ci low disk', dict(ci, FAKE_FREE_KB='1000'), 2),
            ('ci concurrent runtime', dict(ci, FAKE='busy'), 2),
            ('ci redfish kvm pass', dict(ci, FLEET_SITE_PROVIDER='redfish'), 0),
            ('redfish kvm without /dev/kvm', dict(ci, FLEET_SITE_PROVIDER='redfish', FAKE_KVM='absent'), 2),
            ('kvm on an arm64 runtime', {'FLEET_MULTIPLANE_ACCEL': 'kvm'}, 2),
            ('unknown accelerator', {'FLEET_MULTIPLANE_ACCEL': 'auto'}, 2),
            ('unknown runtime', {'FLEET_MULTIPLANE_RUNTIME': 'lima'}, 2),
            ('ci unknown scenario group', dict(ci, FLEET_MULTIPLANE_GROUP='deadline'), 2),
            ('ci flux group pass', dict(ci, FLEET_MULTIPLANE_GROUP='flux'), 0)):
        s = state(); trace.write_text(''); pathlib.Path(str(trace) + '.context').write_text('')
        r = run(['preflight', '--state', str(s), '--root', str(good_root), '--skip-tests'], env)
        check('preflight ' + name, r.returncode == expected, 'exit %s: %s' % (r.returncode, r.stdout[-600:]))
        if name in ('ci unknown scenario group', 'ci flux group pass'):
            pre = json.loads((s / 'evidence/preflight.json').read_text())
            check(name + ' recorded', pre['group'] == env['FLEET_MULTIPLANE_GROUP'] and
                  [c['ok'] for c in pre['checks'] if c['name'] == 'scenario-group'] == [name.endswith('pass')], str(pre['checks']))
        if name == 'ci kvm pass':
            pre = json.loads((s / 'evidence/preflight.json').read_text())
            check('ci runtime recorded', pre['runtime'] == {'mode': 'ci', 'dockerContext': 'default', 'architecture': 'amd64', 'accelerator': 'kvm'}, str(pre['runtime']))
            check('ci checks kvm and keeps the safety checks', {'kvm-device', 'no-concurrent-fleet-runtime', 'runtime-disk', 'runtime-memory', 'runtime-cpus', 'inotify-instances', 'ci-runner', 'amd64-emulation'}
                  <= {c['name'] for c in pre['checks'] if c['ok']}, str(pre['checks']))
            calls = [json.loads(l) for l in trace.read_text().splitlines()]
            check('ci mode never touches colima', not any(c[0] == 'colima' for c in calls), str(calls))
            check('ci mode uses only the selected context', set(pathlib.Path(str(trace) + '.context').read_text().split()) == {'default'})

    # run.sh exports the defaults to every step, and passes overrides through.
    for name, env, want in (
            ('run.sh defaults', {}, {'mode': 'colima', 'dockerContext': 'colima-fleet-acceptance-tcg', 'architecture': 'arm64', 'accelerator': 'tcg'}),
            ('run.sh ci parameters', ci, {'mode': 'ci', 'dockerContext': 'default', 'architecture': 'amd64', 'accelerator': 'kvm'})):
        runs = pathlib.Path(tempfile.mkdtemp(dir=tmp))
        r = subprocess.run(['bash', str(root / 'hack/multiplane/run.sh'), '--preflight-only', '--skip-readiness-tests'], text=True, capture_output=True,
                           env=dict(base, FLEET_MULTIPLANE_STATE_ROOT=str(runs), **env))
        states = list(runs.iterdir())
        pre = json.loads((states[0] / 'evidence/preflight.json').read_text()) if len(states) == 1 else {}
        check(name, r.returncode == 0 and pre.get('runtime') == want, 'exit %s %s: %s' % (r.returncode, pre.get('runtime'), (r.stdout + r.stderr)[-600:]))

    # Bounded phases: pass, fail, blocked passthrough, timeout kills the process group.
    s = state()
    check('phase pass', run(['phase', '--state', str(s), '--name', 'ok', '--timeout', '30', '--', 'sh', '-c', 'echo marker-ok']).returncode == 0)
    check('phase fail', run(['phase', '--state', str(s), '--name', 'bad', '--timeout', '30', '--', 'sh', '-c', 'echo secret-in-stderr >&2; exit 7']).returncode == 1)
    check('phase blocked', run(['phase', '--state', str(s), '--name', 'blocked', '--timeout', '30', '--', 'sh', '-c', 'exit 3']).returncode == 3)
    started = time.monotonic()
    pidfile = s / 'child.pid'
    r = run(['phase', '--state', str(s), '--name', 'slow', '--timeout', '2', '--', 'sh', '-c', 'sleep 300 & echo $! > "$0"; wait', str(pidfile)])
    check('phase timeout code', r.returncode == 4, str(r.returncode))
    check('phase timeout bounded', time.monotonic() - started < 30)
    time.sleep(0.5)
    child = int(pidfile.read_text())
    try:
        os.kill(child, 0); alive = True
    except ProcessLookupError:
        alive = False
    check('phase timeout kills process group', not alive)
    records = [json.loads(l) for l in (s / 'evidence/phases.jsonl').read_text().splitlines()]
    check('phase records', [(x['name'], x['status']) for x in records] == [('ok', 'passed'), ('bad', 'failed'), ('blocked', 'blocked'), ('slow', 'timeout')], str(records))
    check('stdout markers retained', 'marker-ok' in (s / 'phases.log').read_text())
    check('stderr kept private', 'secret-in-stderr' not in (s / 'phases.log').read_text() and 'secret-in-stderr' not in (s / 'evidence/phases.jsonl').read_text())
    check('phase name validated', run(['phase', '--state', str(s), '--name', '../x', '--timeout', '1', '--', 'true']).returncode == 64)

    # Partial output and EOF must not bypass the phase deadline.
    for name, script in (
        ('partial', 'import sys,time; sys.stdout.write("partial"); sys.stdout.flush(); time.sleep(60)'),
        ('closed', 'import os,time; os.close(1); time.sleep(60)'),
    ):
        started = time.monotonic()
        r = run(['phase', '--state', str(state()), '--name', name, '--timeout', '1', '--', sys.executable, '-c', script], timeout=10)
        check(name + ' timeout', r.returncode == 4, r.stdout + r.stderr)
        check(name + ' bounded', time.monotonic() - started < 8)

    # Provider observation reads the site's own view of its store.
    obs = state()
    out = run(['journal', '--state', str(obs)]).stdout
    check('journal reads the site store', 'install-op-1' in out and 'installer-start' in out, out)
    calls = [json.loads(l) for l in trace.read_text().splitlines()]
    check('provider observation only through the cell API', not any(c[0] == 'docker' and 'exec' in c for c in calls)
          and any(c[0] == 'kubectl' and 'exec' in c and 'deploy/fleet-site' in c and 'store' in c for c in calls))

    # Secret scan: every retained credential form is detected and redacted.
    s = state(); (s / 'evidence').mkdir()
    (s / 'provider').mkdir(); (s / 'provider/tokens.csv').write_text('a' * 64 + ',bootstrap,bootstrap,system:masters\n')
    (s / 'hub.json').write_text(json.dumps({'users': [{'user': {'token': 'k' * 40}}]}))
    boot = s / 'provider-private/site/devices/0123/vmboot'; boot.mkdir(parents=True)
    (boot / 'k.json').write_text(json.dumps({'operation': 'x', 'fence': 1, 'receipt': 'r' * 64, 'token': 'b' * 64}))
    (s / 'host.yaml').write_text('users:\n- user:\n    client-key-data: ' + 'K' * 48 + '\n')
    (s / 'evidence/clean.json').write_text('{"ok":true}')
    check('scan clean', run(['scan', '--state', str(s)]).returncode == 0)
    (s / 'worker.token').write_text('w' * 40 + '\n')
    for secret in ('a' * 64, 'k' * 40, 'b' * 64, 'K' * 48, 'w' * 40):
        (s / 'evidence/leak.json').write_text('{"v":"%s"}' % secret)
        check('scan detects ' + secret[0], run(['scan', '--state', str(s)]).returncode == 1)
        check('scan redacts ' + secret[0], secret not in (s / 'evidence/leak.json').read_text())
    (s / 'evidence/leak.json').unlink()
    (s / 'evidence/nested').mkdir()
    (s / 'evidence/nested/deep.json').write_text('{"v":"%s"}' % ('w' * 40))
    check('scan detects a nested leak', run(['scan', '--state', str(s)]).returncode == 1)
    check('scan redacts the nested file itself', 'w' * 40 not in (s / 'evidence/nested/deep.json').read_text())
    check('scan is clean after redaction', run(['scan', '--state', str(s)]).returncode == 0)

    # Result: status mapping and retained owned containers. Exit 0 is passed
    # only with the completion marker run.sh writes last.
    s = state(); (s / 'prefix').write_text('fleet-mp-0000aaaa\n')
    (s / 'completed').write_text('')
    for code, status in ((0, 'passed'), (1, 'failed'), (2, 'preflight-failed'), (3, 'blocked'), (4, 'timeout'), (143, 'interrupted'), (130, 'interrupted')):
        run(['result', '--state', str(s), '--exit-code', str(code)])
        res = json.loads((s / 'evidence/result.json').read_text())
        check('result ' + status, res['status'] == status and res['productionAuthority'] is False)
    check('result lists retained containers', res['retainedContainers'] == [{'name': 'fleet-mp-0000aaaa-vm', 'state': 'exited'}], str(res['retainedContainers']))
    check('result keeps unknown custody', 'Unknown' in res['custody'])

    # Verify: a pass needs status passed, every phase passed, teardown passed
    # and no retained container, whatever the exit code said.
    def verified(result, *args):
        s = state(); (s / 'evidence').mkdir(); (s / 'evidence/result.json').write_text(json.dumps(result))
        return run(['verify', '--state', str(s), *args]).returncode
    good = {'status': 'passed', 'exitCode': 0, 'group': 'flux', 'retainedContainers': [], 'phases': [{'name': 'build', 'status': 'passed'}, {'name': 'teardown', 'status': 'passed'}]}
    check('verify passes a completed run', verified(good) == 0)
    check('verify passes the expected scenario group', verified(good, '--group', 'flux') == 0)
    check('verify refuses another scenario group', verified(good, '--group', 'release') == 1)
    check('verify refuses a run that recorded no group', verified({k: v for k, v in good.items() if k != 'group'}, '--group', 'all') == 1)
    for name, change in (('interrupted', {'status': 'interrupted', 'exitCode': 1}), ('timeout', {'status': 'timeout', 'exitCode': 4}),
                         ('a failed phase', {'phases': [{'name': 'build', 'status': 'timeout'}, {'name': 'teardown', 'status': 'passed'}]}),
                         ('no teardown', {'phases': [{'name': 'build', 'status': 'passed'}, {'name': 'stop', 'status': 'passed'}]}),
                         ('retained containers', {'retainedContainers': [{'name': 'fleet-mp-0000aaaa-vm', 'state': 'exited'}]})):
        check('verify refuses ' + name, verified(dict(good, **change)) == 1)
    s = state()
    check('verify refuses a missing result', run(['verify', '--state', str(s)]).returncode == 1)

    # Teardown refuses without passed acceptance, before touching the runtime.
    s = state(); (s / 'prefix').write_text('fleet-mp-0000aaaa\n'); (s / 'evidence').mkdir()
    trace.write_text('')
    r = subprocess.run(['bash', str(root / 'hack/multiplane/teardown.sh'), str(s)], text=True, capture_output=True, env=base)
    check('teardown refuses unknown', r.returncode == 1 and 'refusing' in r.stderr, r.stderr)
    (s / 'evidence/summary.json').write_text('{"acceptance":"failed"}')
    r = subprocess.run(['bash', str(root / 'hack/multiplane/teardown.sh'), str(s)], text=True, capture_output=True, env=base)
    check('teardown refuses failed summary', r.returncode == 1)
    (s / 'evidence/summary.json').write_text('{"acceptance":"passed"}')
    r = subprocess.run(['bash', str(root / 'hack/multiplane/teardown.sh'), str(s)], text=True, capture_output=True, env=base)
    check('teardown refuses a summary that claims the run passed', r.returncode == 1)
    check('teardown refusal is effect-free', trace.read_text() == '')
    (s / 'prefix').write_text('other-prefix\n')
    r = subprocess.run(['bash', str(root / 'hack/multiplane/teardown.sh'), str(s), '--discard-unknown'], text=True, capture_output=True, env=base)
    check('teardown rejects foreign prefix', r.returncode == 1 and trace.read_text() == '')
    r = subprocess.run(['bash', str(root / 'hack/multiplane/run.sh'), '--bogus'], text=True, capture_output=True, env=base)
    check('run usage', r.returncode == 64)

    # Static guards for runtime-only step code the offline fakes cannot execute.
    for f in sorted((root / 'hack/multiplane').glob('*.*')):
        if f.suffix in ('.sh', '.py') and not f.name.startswith('test-'):
            text = f.read_text()
            check('docker context is the run parameter: ' + f.name, 'DOCKER_CONTEXT=colima' not in text and "['DOCKER_CONTEXT']='colima" not in text
                  and "['DOCKER_CONTEXT'] = 'colima" not in text and "'context','inspect','colima" not in text)
    run_text = (root / 'hack/multiplane/run.sh').read_text()
    check('site binary built for the selected architecture', 'GOARCH="$FLEET_MULTIPLANE_ARCH"' in run_text and 'GOARCH=arm64' not in run_text)
    services_text = (root / 'config/site/services/services.yaml').read_text()
    check('site accelerator is the run parameter', 'FLEET_LOCAL_VM_ACCEL, value: tcg' not in services_text
          and services_text.count('{name: FLEET_LOCAL_VM_ACCEL, value: "${FLEET_LOCAL_VM_ACCEL}"}') == 2)
    runtime_text = (root / 'hack/local-vm/site-runtime').read_text()
    bmc_text = (root / 'config/site/redfish/services/kustomization.yaml').read_text()
    adapter_text = (root / 'hack/redfish-lab/fleet_lab_adapter.py').read_text()
    check('lab BMC runs targets only under the runtime accelerator', '{name: FLEET_LAB_ACCEL, value: "${FLEET_LOCAL_VM_ACCEL}"}' in bmc_text
          and adapter_text.count('require_accelerator()') == 3 and "('kvm' if ACCEL == 'kvm' else 'qemu')" in adapter_text)
    check('site runtime requires the KVM device and publishes its accelerator', 'kvm) [ -c /dev/kvm ]' in runtime_text and ' *) echo' in runtime_text
          and '"$sock/accelerator"' in runtime_text)
    steps = (root / 'hack/multiplane/steps.sh').read_text()
    evidence = (root / 'hack/multiplane/evidence.py').read_text()
    # The partition marker is counted from real output only: the shell's
    # trace of its printf shows the format, and a kernel message may prefix it.
    import re as _re
    partitioned = _re.compile(_re.search(r"PARTITIONED = re.compile\(r'([^']+)'\)", evidence).group(1))
    receipt = 'ab' * 32
    traced = subprocess.run(['sh', '-xc', "printf 'FLEET-PARTITIONED:%s\\n' \"$1\"", 'sh', receipt], text=True, capture_output=True)
    log = traced.stderr + '[    1.5] vda: vda1\n' + traced.stdout.replace('FLEET-', '[    1.6] virtio_blk: ok FLEET-', 1)
    init = (root / 'hack/local-vm/init').read_text().splitlines()
    commands = [line for line in init if line.strip() and not line.lstrip().startswith('#')]
    check('init prints the partition marker after sfdisk', any(
        partition.endswith('| sfdisk /dev/$disk') and marker == "[ \"$delivery\" = media ] || printf 'FLEET-PARTITIONED:%s\\n' \"$receipt\""
        for partition, marker in zip(commands, commands[1:])))
    check('partition marker ignores its own trace', 'FLEET-PARTITIONED:' in traced.stderr and partitioned.findall(log) == [receipt], log)
    check('partition marker counts a second partition', partitioned.findall(log + traced.stdout) == [receipt, receipt])
    for name, text in (('steps', steps), ('evidence', evidence), ('harness', harness.read_text())):
        check('no docker process launch in site execution: ' + name, '-vm' not in text and 'cell.pid' not in text)
    import importlib.util
    spec = importlib.util.spec_from_file_location('harness', harness)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    downloads = '\n'.join('go: downloading example.com/module%d v1.0.0' % n for n in range(40))
    timeout = 'ok  \texample.com/a\t1.2s\npanic: test timed out after 20m0s\n\trunning tests:\nFAIL\texample.com/b\t1200.1s\nFAIL\n'
    check('a timed out package is named', module.failing_tests(timeout, downloads) == 'panic: test timed out after 20m0s; FAIL\texample.com/b\t1200.1s', module.failing_tests(timeout, downloads))
    check('a failed test is named', module.failing_tests('--- FAIL: TestB (0.1s)\n' + timeout, downloads) == 'TestB')
    check('other failures show the end of the output', module.failing_tests('', 'timed out after 1500s') == 'timed out after 1500s')
    sequence = (root / 'hack/multiplane/acceptance.sh').read_text()
    order = ['custody-crd-rules', 'import-inert', 'staff-access', 'commission-dispatch', 'commission', 'commission-settle', 'allocate', 'verify-contention', 'tenant-isolation', 'admit-install', 'await-delivery', 'partition', 'dispatch', 'complete',
             'partition-readiness', 'heal', 'install', 'install-repeat',
             'reflection-faults', 'release', 'release-status-a',
             'reuse', 'reuse-status', 'delivery-faults', 'deadline-admit', 'machine-delete', 'deadline-failed', 'release-b', 'deadline-released', 'release-status-b',
             'wrong-location', 'boot-denials', 'flux-final', 'evidence']
    positions = [sequence.find(' ' + name + ' ') for name in order]
    check('acceptance phase order', all(p >= 0 for p in positions) and positions == sorted(positions), str(list(zip(order, positions))))
    # Every CI run takes each suite in the all group.
    workflow = (root / '.github/workflows/multiplane-acceptance.yml').read_text()
    check('every CI run takes each suite in the all group',
          "|| '[{\"mode\":\"localvm\",\"group\":\"all\"},{\"mode\":\"redfish\",\"group\":\"all\"},{\"mode\":\"media\",\"group\":\"all\"}]') }}" in workflow
          and '"group":"flux"' not in workflow and '"group":"release"' not in workflow
          and '--group "$FLEET_MULTIPLANE_GROUP"' in workflow and '[ "$RESULT" = success ]' in workflow)
    # Each group gates exactly its scenarios in both suites; the rest run in every group.
    import re as _re
    release_group = ['reflection-faults', 'release', 'release-status-a', 'reuse', 'reuse-status', 'delivery-faults', 'deadline-admit',
                     'machine-delete', 'deadline-failed', 'release-b', 'deadline-released', 'release-status-b', 'wrong-location', 'boot-denials']
    # The Redfish suite checks consumer A's ordinary release wipe as soon as
    # the release ends, and after the libvirt sequence runs a later cycle of
    # the server whose stranded release a staff recovery finishes.
    recovered_group = release_group[:2] + ['release-wiped'] + release_group[2:] + [
        'recycle-machine', 'reallocate-b', 'install-b', 'release-strand', 'release-recovery-stale', 'release-recovery', 'release-recovered']
    for suite, want in (('acceptance.sh', release_group), ('acceptance-redfish.sh', recovered_group)):
        text = (root / 'hack/multiplane' / suite).read_text()
        blocks = {g: [l.split()[1] for l in b.strip().splitlines()] for g, b in _re.findall(r'^if runs (\w+); then\n(.*?)^fi$', text, _re.M | _re.S)}
        check(suite + ' flux group', 'flux' not in blocks, str(blocks.get('flux')))
        check(suite + ' release group', blocks.get('release') == want, str(blocks.get('release')))
    redfish_text = (root / 'hack/multiplane/acceptance-redfish.sh').read_text()
    for name, command in (('release-wiped', 'released'), ('recycle-machine', 'machine'), ('release-strand', 'strand'), ('release-recovery-stale', 'stale'), ('release-recovery', 'recover')):
        check('recovery phase runs its step: ' + name, _re.search(r'^ ph %s \d+ python3 hack/multiplane/recovery_steps.py %s "\$state"$' % (name, command), redfish_text, _re.M) is not None)
    for name, command in (('release', 'release'), ('reallocate-b', 'reallocate-b'), ('install-b', 'install-b'), ('release-recovered', 'release-b')):
        check('host phase runs its command: ' + name, _re.search(r'^ ph %s \d+ "\$host" %s --config "\$state/acceptance.json"$' % (name, command), redfish_text, _re.M) is not None)
    check('the later cycle runs only after consumer B\'s release and the boot denials', redfish_text.index('step boot-denials') < redfish_text.index('ph recycle-machine'))
    for name in order:
        if name in ('custody-crd-rules', 'commission', 'allocate', 'admit-install', 'install', 'install-repeat', 'release', 'reuse', 'release-b', 'reflection-faults', 'evidence'):
            continue
        check('step implemented: ' + name, ' %s)' % name in steps or '|%s)' % name in steps or ' %s|' % name in steps)

    # The GitOps behavior scenarios that test packaging run only in the Flux
    # qualification suite, after one completed installation.
    qualification = (root / 'hack/multiplane/flux-qualification.sh').read_text()
    redfish_sequence = (root / 'hack/multiplane/acceptance-redfish.sh').read_text()
    for name in ('drift', 'restart'):
        check('acceptance evidence does not require ' + name, 'flux-%s' % name not in evidence, name)
        check('scenario only in qualification: ' + name, 'flux %s ' % name in qualification and ' %s ' % name not in sequence and ' %s ' % name not in redfish_sequence)
        check('scenario evidence checked: ' + name, "'%s':" % name in (root / 'hack/multiplane/flux.py').read_text().split('SCENARIOS = ')[1].split('\n\n')[0])
    q_order = ['commission-dispatch', 'commission', 'commission-settle', 'allocate', 'admit-install', 'await-delivery', 'dispatch', 'complete', 'install', 'drift', 'restart',
               'release', 'release-status-a', 'flux-final', 'evidence']
    q_positions = [qualification.find(' ' + name + ' ') for name in q_order]
    check('qualification phase order', all(p >= 0 for p in q_positions) and q_positions == sorted(q_positions), str(list(zip(q_order, q_positions))))
    check('step implemented: complete', ' complete)' in steps)
    check('flux-final stays in both acceptance modes', 'step flux-final ' in sequence and 'step flux-final ' in redfish_sequence)
    for arg in (['--suite'], ['--suite', 'bogus'], ['--suite', '--redfish']):
        r = subprocess.run(['bash', str(root / 'hack/multiplane/run.sh'), *arg], text=True, capture_output=True, env=base)
        check('run usage: ' + ' '.join(arg), r.returncode == 64, str(r.returncode))
    # The qualification suite's own evidence check, over synthetic state.
    s = state()
    (s / 'prefix').write_text('fleet-mp-0000aaaa\n')
    (s / 'evidence').mkdir(exist_ok=True)
    flux_py = (root / 'hack/multiplane/flux.py').read_text()
    scenario_lines = [l.split("': '", 1)[1].rstrip("',}") for l in flux_py.split('SCENARIOS = ')[1].split('\n\n')[0].splitlines()]
    q_markers = ['flux-verify: 3 clusters Ready', 'cell Flux applied the dispatch revision', 'complete: the site process completed the install', 'install: verified',
               'release: verified', 'release-status-a: consumer-a Machine Released', 'flux-final: platform, hub and cell Ready', 'one writer per site object']
    for name in ['flux-verify', 'flux-initial', 'flux-ownership-final', 'flux-drift', 'flux-restart', 'site-rbac']:
        (s / 'evidence' / (name + '.json')).write_text('{}')
    rev = {'revision': 3, 'digest': 'sha256:' + '1' * 64, 'purpose': 'enable dispatch', 'gitHead': 'f' * 40, 'contentSumsSHA256': '2' * 64, 'files': 1, 'fluxRevision': 'r3@sha256:1'}
    (s / 'flux-revisions.json').write_text(json.dumps([rev]))
    snap = {'sources': {'flux-system/fleet-gitops': {'artifactRevision': 'r3@sha256:1'}}, 'kustomizations': {'flux-system/fleet-cluster': {'lastAppliedRevision': 'r3@sha256:1', 'suspend': False}}}
    (s / 'evidence/flux-final.json').write_text(json.dumps({c: snap for c in ('platform', 'hub', 'cell')}))
    def qualify():
        return subprocess.run([sys.executable, str(root / 'hack/multiplane/flux.py'), 'qualification-evidence', str(s)], text=True, capture_output=True, env=base, cwd=root)
    (s / 'phases.log').write_text('\n'.join(q_markers + [m for m in scenario_lines if m != scenario_lines[1]]))
    r = qualify()
    check('qualification evidence refuses a missing scenario', r.returncode != 0 and not (s / 'evidence/summary.json').exists(), r.stdout + r.stderr[-300:])
    (s / 'phases.log').write_text('\n'.join(q_markers + scenario_lines))
    r = qualify()
    summary = json.loads((s / 'evidence/summary.json').read_text()) if (s / 'evidence/summary.json').exists() else {}
    check('qualification evidence verifies', r.returncode == 0 and summary.get('suite') == 'flux-qualification' and summary.get('acceptance') == 'evidence-verified'
          and summary.get('scenarios') == ['drift', 'restart'], r.stdout + r.stderr[-400:])
    s = state(); (s / 'suite').write_text('flux-qualification\n')
    r = run(['result', '--state', str(s), '--exit-code', '1'])
    check('result records the suite', json.loads((s / 'evidence/result.json').read_text())['suite'] == 'flux-qualification' and 'suite=flux-qualification' in r.stdout, r.stdout)

    # The custody CRD rule phase proves the provider project API enforces the
    # CEL rules in its own namespace, then deletes every object it created, in
    # both modes. The CRDs belong to the provider project; it installs none.
    rules = (root / 'hack/multiplane/custody_crd_rules.py').read_text()
    redfish_sequence = (root / 'hack/multiplane/acceptance-redfish.sh').read_text()
    check('custody CRD rules run in both modes', 'ph custody-crd-rules ' in sequence and 'ph custody-crd-rules ' in redfish_sequence)
    check('custody CRD rules install nothing and remove what they create', 'crds' not in rules
          and "'delete', kind, name" in rules and "'Namespace'" not in rules and "namespace = 'fleet-rules'" in rules)
    check('custody CRD rules evidence is checked', "custody-crd-rules.json" in evidence and 'custody-crd-rules: the provider project API refused' in evidence)

    # The site is one Deployment that Flux owns. Only its guest runtime is
    # privileged, and nothing in it claims storage.
    services = (root / 'config/site/services/services.yaml').read_text()
    check('the site is one Deployment', services.count('kind: Deployment\n') == 1 and 'kind: Job' not in services)
    check('only the runtime is privileged', services.count('privileged: true') == 1)
    check('services own no volume', 'PersistentVolumeClaim' not in services and 'kind: StorageClass' not in services)
    check('boot Service at a fixed ClusterIP', 'clusterIP: "${FLEET_BOOT_SERVICE_IP}"' in services)
    check('dispatch is a mounted file the site reads each pass', 'binaryData:\n  methods: ${FLEET_SITE_DELIVERY_METHODS}\n' in services and '  dispatch: ${FLEET_SITE_DISPATCH}\n' in services
          and '--dispatch-file, /etc/fleet-site-delivery/dispatch' in services)

    # Imperative service installation is gone: only Flux installs services.
    run_sh = (root / 'hack/multiplane/run.sh').read_text()
    for name in ('run.sh', 'steps.sh', 'site.sh', 'topology.sh', 'milo.py', 'roles.py', 'verify-rbac.py'):
        text = (root / 'hack/multiplane' / name).read_text()
        check('no helm install in ' + name, 'helm install' not in text and 'helm upgrade' not in text)
        check('no manifest apply of config in ' + name, not any(x in text for x in ("apply -f config/", "'apply','-f','config/multiplane", "'apply','-f','config/site", 'kind load')))
    check('no docker-run Milo API', 'docker' not in (root / 'hack/multiplane/milo.py').read_text().replace("os.environ['DOCKER_CONTEXT']", ''))
    for f in ('flux-tools', 'topology', 'flux-source', 'flux-bootstrap-$c', 'flux-platform', 'flux-milo', 'federation-enrollment', 'flux-site', 'flux-verify'):
        check('bootstrap phase present: ' + f, 'ph %s ' % f in run_sh or 'ph "%s" ' % f in run_sh)
    check('dispatch is a source revision', "--site dispatch" in steps and 'kubectl patch' not in steps)
    steps_py = (root / 'hack/multiplane/media_steps.py').read_text()
    # The stale-fence probe's opens must be well-formed, so only the fence
    # decides the cell worker's answer: the body it sends has exactly the
    # fields a window open takes, by key, not by a name seen anywhere.
    import ast
    server = (root / 'internal/site/redfishwork/mediaserver.go').read_text()
    fields = re.findall(r'json:"([a-zA-Z0-9]+)', server[server.index('type OpenRequest struct'):server.index('}', server.index('type OpenRequest struct'))])
    stale = next(n for n in ast.parse(steps_py).body if isinstance(n, ast.FunctionDef) and n.name == 'stale_fence')
    bodies = [n.value for n in ast.walk(stale) if isinstance(n, ast.Assign) and [getattr(t, 'id', None) for t in n.targets] == ['body'] and isinstance(n.value, ast.Dict)]
    sent = [k.value for k in bodies[0].keys if isinstance(k, ast.Constant)] if len(bodies) == 1 else []
    check('the stale-fence probe sends exactly the window open fields', fields and sorted(sent) == sorted(fields), 'sent %s, open takes %s' % (sorted(sent), sorted(fields)))
    arms = re.findall(r'^\s+arm\(([^,)]*)', steps_py, re.M)
    check('every media lab fault is armed with the run state', arms and all(a == 's' for a in arms), str(arms))
    graph = (root / 'config/site/redfish/services/kustomization.yaml').read_text()
    report_from = re.search(r'FLEET_MEDIA_REPORT_FROM, value: ([0-9./]+)', graph)
    central = (root / 'hack/multiplane/media-central.sh').read_text()
    clients = re.search(r'--clients "?(\S+?)"? ', central)
    check('the central media service admits the site\'s report range as clients',
          report_from is not None and clients is not None and report_from.group(1) in clients.group(1).split(','))
    media = (root / 'hack/multiplane/media_steps.py').read_text()
    observer = (root / 'config/site/services/services.yaml').read_text()
    check('the delivery declaration is site enrollment, changed by a source revision',
          "'--delivery-methods'" in media and 'coordinator.sh' not in media and 'DeliveryMethods' not in run_sh
          and 'name: fleet-site-delivery' in observer and 'binaryData:\n  methods: ${FLEET_SITE_DELIVERY_METHODS}' in observer
          and '--delivery-methods, /etc/fleet-site-delivery/methods' in observer)
    check('fault injection suspends Flux first', 'suspend milo-consumer-a true' in steps and '"suspend":true' in (root / 'hack/multiplane/reflection-faults.py').read_text())
    check('RBAC revocation repaired by Flux, not the harness', "'apply'" not in (root / 'hack/multiplane/verify-rbac.py').read_text())
    for path in ('config/multiplane/coordination/crd.yaml',
                 'config/multiplane/karmada/karmada.yaml', 'config/multiplane/karmada-members/members.yaml'):
        check('prune-protected: ' + path, 'kustomize.toolkit.fluxcd.io/prune: disabled' in (root / path).read_text())
    cell_layers = (root / 'config/multiplane/clusters/cell/cell.yaml').read_text()
    site_layers = (root / 'config/multiplane/clusters/cell-site/site.yaml').read_text()
    base_layer = cell_layers.split('name: fleet-site-base')[1].split('\n---')[0]
    services_layer = site_layers.split('name: fleet-site-services')[1].split('\n---')[0]
    check('the site layer waits for its base', '{name: fleet-site-base' in services_layer)
    check('site layers use scoped identities', 'serviceAccountName: fleet-site-services-reconciler' in services_layer)
    r = subprocess.run([sys.executable, str(root / 'hack/multiplane/test-flux.py'), str(root)], text=True, capture_output=True)
    check('flux source and scenario tests', r.returncode == 0, (r.stdout + r.stderr)[-1500:])

if failures:
    print('FAIL multi-plane harness tests:\n  ' + '\n  '.join(failures))
    sys.exit(1)
print('PASS multi-plane harness tests')
PY
