#!/usr/bin/env python3
"""Shared local acceptance helpers: preflight, bounded phases, sanitized results.

Exit codes are part of the harness contract (see docs/operations/multiplane.md):
0 passed, 1 failed, 2 preflight failed, 3 blocked by implementation readiness,
4 bounded wait expired, 5 a resumed run completed (never a pass), 64 usage.
Nothing here deletes resources.
"""
import argparse
import datetime
import fcntl
import hashlib
import json
import os
import pathlib
import re
import shutil
import signal
import subprocess
import sys
import time

PROFILE = os.environ.get('FLEET_MULTIPLANE_PROFILE', 'fleet-acceptance-tcg')
# Run parameters (docs/operations/multiplane.md#ci-mode). The defaults are the
# task-owned Colima profile: an arm64 runtime running the amd64 guest under
# TCG. CI mode uses a disposable GitHub-hosted runner's own Docker daemon.
RUNTIME = os.environ.get('FLEET_MULTIPLANE_RUNTIME', 'colima')
CONTEXT = os.environ.get('FLEET_MULTIPLANE_DOCKER_CONTEXT', 'colima-' + PROFILE)
ARCH = os.environ.get('FLEET_MULTIPLANE_ARCH', 'arm64')
ACCEL = os.environ.get('FLEET_MULTIPLANE_ACCEL', 'tcg')
# Scenario group: all runs every scenario in one topology. CI shards a suite
# into flux and release, each on its own runner after the same setup and core
# install scenarios, and requires both to pass.
GROUP = os.environ.get('FLEET_MULTIPLANE_GROUP', 'all')
GROUPS = ('all', 'flux', 'release')
DOCKER_ARCHITECTURES = {'arm64': ('aarch64', 'arm64'), 'amd64': ('x86_64', 'amd64')}
CI_ENDPOINT = 'unix:///var/run/docker.sock'
EXIT_PASSED, EXIT_FAILED, EXIT_PREFLIGHT, EXIT_BLOCKED, EXIT_TIMEOUT, EXIT_RESUMED, EXIT_USAGE = 0, 1, 2, 3, 4, 5, 64
STATUS_BY_EXIT = {EXIT_PASSED: 'passed', EXIT_FAILED: 'failed', EXIT_PREFLIGHT: 'preflight-failed',
                  EXIT_BLOCKED: 'blocked', EXIT_TIMEOUT: 'timeout', EXIT_RESUMED: 'resumed', EXIT_USAGE: 'usage'}
# A run or phase ended by a signal exits 128 plus the signal number.
INTERRUPT_SIGNALS = (signal.SIGTERM, signal.SIGINT, signal.SIGHUP)
# run.sh writes these markers as its last act, so exit 0 without one is an
# interrupted run, never a pass.
COMPLETED, PREFLIGHT_COMPLETED = 'completed', 'preflight-completed'


class Interrupted(Exception):
    pass
DEBIAN = 'debian:bookworm-slim@sha256:734a72b3d6142a71993b4bc580ca01d8ca687f77a2c422d96a961d3376b179bc'
# Subcommands and errors the live harness depends on. A missing one blocks before any resource exists.
REQUIRED_SOURCE_MARKERS = tuple('"%s"' % c for c in ('seed', 'commission', 'allocate', 'admit-install', 'install', 'release', 'release-b', 'reuse',
                                                     'coordinator', 'image', 'boot-service', 'boot-denials', 'site-worker', 'site-observer',
                                                     'admit-install-b', 'recovery-mismatch', 'probe-unallocatable', 'tenant-isolation')) + ('multiplane.ErrLocationNotServed',)
READINESS_PACKAGES = ('./internal/coordination', './internal/custody', './internal/site/...', './internal/multiplane', './cmd/fleet-multiplane')
# Redfish mode (run.sh --redfish) adds its executor and probe to the readiness gate.
PROVIDER = os.environ.get('FLEET_SITE_PROVIDER', 'libvirt')
if PROVIDER == 'redfish':
    REQUIRED_SOURCE_MARKERS += ('"redfish-probe"', 'redfish.NewPinnedClient')
    READINESS_PACKAGES += ('./internal/redfish',)
# The one Device the acceptance allocates, as the site store names it. In
# Redfish mode it is enrolled as lab target A (System-1), a persistent domain.
DEVICE = 'fleet-provider/synthetic-device-central-01'
LAB_DOMAIN = 'fleet-lab-target-a'
# The site store on the cell's retained volume (internal/site/store.go): one
# directory per Device, named by the first 16 bytes of the Device's SHA-256.
SITE_STORE = '/var/lib/fleet-local/site'


def device_dir(device=DEVICE):
    return SITE_STORE + '/devices/' + hashlib.sha256(device.encode()).hexdigest()[:32]


STATE_PATH = device_dir() + '/state.json'
RESULTS_DIR = device_dir() + '/results'
# The journaled step that ends each kind, in either mode (internal/site/vmwork
# and internal/site/redfishwork).
FINAL_STEPS = {'DeviceInstallation': ('disk-verified',), 'DeviceWipe': ('wipe', 'wipe-verified')}
# Provider-project custody records, read with the provider's bootstrap credential.
CUSTODY_KINDS = ('devicecustodies.fleet.datumapis.com', 'deviceinstallations.fleet.datumapis.com', 'devicewipes.fleet.datumapis.com',
                 'devicepoweroperations.fleet.datumapis.com', 'devicerecoveries.fleet.datumapis.com', 'devicecommissionings.fleet.datumapis.com', 'devicecommissioningplans.fleet.datumapis.com',
                 'devicecommissioningplanapprovals.fleet.datumapis.com', 'machineallocations.metal.datumapis.com')


def now():
    return datetime.datetime.now(datetime.timezone.utc).isoformat()


def env():
    e = dict(os.environ)
    e['DOCKER_CONTEXT'] = CONTEXT
    return e


def capture(args, timeout=60, **kw):
    """Bounded command; returns (code, stdout, stderr). Missing tools return 127."""
    try:
        r = subprocess.run(args, text=True, capture_output=True, timeout=timeout, env=kw.pop('env', env()), **kw)
        return r.returncode, r.stdout, r.stderr
    except FileNotFoundError:
        return 127, '', args[0] + ' not found'
    except subprocess.TimeoutExpired:
        return 124, '', 'timed out after %ss' % timeout


def evidence_dir(state):
    d = pathlib.Path(state) / 'evidence'
    d.mkdir(mode=0o700, parents=True, exist_ok=True)
    return d


def write_json(path, value):
    path = pathlib.Path(path)
    tmp = path.with_suffix(path.suffix + '.tmp')
    tmp.write_text(json.dumps(value, indent=2, sort_keys=True) + '\n')
    tmp.chmod(0o600)
    tmp.replace(path)


# ---------------------------------------------------------------- preflight

def state_roots():
    """Where runs keep state: this run's root and the default. Tests confine
    every search with FLEET_MULTIPLANE_STATE_ROOTS (colon-separated)."""
    roots = os.environ.get('FLEET_MULTIPLANE_STATE_ROOTS') or os.environ.get('FLEET_MULTIPLANE_STATE_ROOT', '/tmp') + ':/tmp'
    return sorted({pathlib.Path(r) for r in roots.split(':') if r})


def running_fleet_containers():
    code, out, _ = capture(['docker', 'ps', '--format', '{{.Names}}'], 30)
    return code, sorted(n for n in out.split() if re.match(r'^fleet-(local|mp)-', n))


def live_run(prefix):
    """The state directory of the live run that owns a container prefix, or
    None. A run is live while any process names its state directory; a run
    that exited and left containers running has none. A run is between
    processes only briefly, so it is looked for three times."""
    for state in (d for r in state_roots() for d in r.glob('fleet-multiplane.*')):
        try:
            if (state / 'prefix').read_text().strip() != prefix:
                continue
        except OSError:
            continue
        for attempt in range(3):
            code, out, _ = capture(['pgrep', '-f', '--', re.escape(str(state))], 10, env=dict(os.environ))
            pids = out.split() if code == 0 else []
            # A coordinator outlives a run killed outright; it alone is not a live run.
            code, out, _ = capture(['ps', '-o', 'command=', '-p', ','.join(pids)], 10, env=dict(os.environ)) if pids else (1, '', '')
            if any(' coordinator --config ' not in c for c in out.splitlines() if c.strip()):
                return str(state)
            time.sleep(1)
        return None
    return None


def contention_checks(check, wait=0, allow_prefix=None):
    """Checks another run on the profile can change. run.sh repeats them while
    it holds the runtime lock, so no two runs can both pass them. With wait,
    containers of a live run that does not take the lock (an older checkout)
    are waited for, up to wait seconds; anything else fails at once."""
    deadline, last, expired = time.monotonic() + wait, 0.0, False
    while True:
        code, active = running_fleet_containers()
        active = [n for n in active if not (allow_prefix and n.startswith(allow_prefix + '-'))]
        prefixes = sorted({m.group(0) for m in (re.match(r'^fleet-mp-[a-f0-9]{8}', n) for n in active) if m})
        owners = {p: live_run(p) for p in prefixes} if wait and code == 0 else {}
        waitable = active and len(prefixes) and all(owners.values()) and all(n.startswith(tuple(prefixes)) for n in active)
        if not waitable:
            break
        if time.monotonic() >= deadline:
            expired = bool(wait)
            break
        if time.monotonic() - last >= 60:
            print('lock %s: held; waiting for a run without the lock to finish: %s' % (PROFILE, ', '.join('%s (%s)' % kv for kv in owners.items())),
                  file=sys.stderr, flush=True)
            last = time.monotonic()
        time.sleep(15)
    check('no-concurrent-fleet-runtime', code == 0 and not active, ('running: ' + ', '.join(active[:6])) if active else 'none running; stopped diagnostics are left untouched')
    free = vm_free_bytes()
    check('runtime-disk', free is not None and free >= 12 * 2**30, ('%.1f GiB free in docker data root; 12 GiB required' % (free / 2**30)) if free is not None else 'unable to read docker data-root free space')
    return expired


def readiness_digest(root):
    """Digest of every source the readiness gate tests and the run builds."""
    root = pathlib.Path(root)
    paths = [p for name in ('internal', 'cmd') for p in (root / name).rglob('*') if p.is_file() and '__pycache__' not in p.parts]
    paths += [root / n for n in ('go.mod', 'go.sum') if (root / n).is_file()]
    h = hashlib.sha256()
    for p in sorted(paths):
        h.update(str(p.relative_to(root)).encode() + b'\0' + hashlib.sha256(p.read_bytes()).digest())
    return h.hexdigest()


def readiness_checks(check, args):
    """The implementation gate. It records the digest of the sources it
    gated, so a run that queued can tell whether they changed while it waited."""
    root = pathlib.Path(args.root)
    digest = readiness_digest(root)
    main = (root / 'cmd/fleet-multiplane/main.go')
    source = main.read_text() if main.exists() else ''
    missing = [c for c in REQUIRED_SOURCE_MARKERS if c not in source]
    check('implementation:subcommands', not missing, ('missing: ' + ', '.join(missing)) if missing else 'all harness subcommands and denial errors present', 'readiness')
    if args.skip_tests:
        check('implementation:tests', True, 'skipped by caller', 'readiness')
    else:
        code, out, err = capture(['go', 'test', '-race', '-count=1', *READINESS_PACKAGES], 900, cwd=str(root), env=dict(os.environ))
        failing = sorted(set(re.findall(r'--- FAIL: (\S+)', out + err)))
        check('implementation:tests', code == 0, 'passed' if code == 0 else 'failing: ' + (', '.join(failing[:8]) or (out + err).strip()[-300:]), 'readiness')
    (pathlib.Path(args.state) / 'readiness-SHA256').write_text(digest + '\n')


def record_preflight(args, checks, code):
    path = evidence_dir(args.state) / 'preflight.json'
    earlier = json.loads(path.read_text())['checks'] if args.checks == 'contention' and path.exists() else []
    earlier = [c for c in earlier if c['name'] not in {n['name'] for n in checks}]
    write_json(path, {'schemaVersion': 1, 'observedAt': now(), 'profile': PROFILE, 'status': STATUS_BY_EXIT[code], 'checks': earlier + checks,
                      'runtime': {'mode': RUNTIME, 'dockerContext': CONTEXT, 'architecture': ARCH, 'accelerator': ACCEL}, 'group': GROUP})
    for c in checks:
        print('%-4s %-34s %s' % ('ok' if c['ok'] else 'FAIL', c['name'], c['detail']))
    return code


def preflight(args):
    checks = []

    def check(name, ok, detail='', kind='preflight'):
        checks.append({'name': name, 'ok': bool(ok), 'detail': detail, 'kind': kind})
        return ok

    if args.checks == 'contention':
        # The wait for a run without the lock shares the lock's bound.
        lock_record = evidence_dir(args.state) / 'lock.json'
        waited = json.loads(lock_record.read_text()).get('waitedSeconds', 0) if lock_record.exists() else 0
        expired = contention_checks(check, max(0, args.wait - int(waited)), args.allow_prefix)
        # Sources edited while the run queued are gated again, under the lock.
        gated = pathlib.Path(args.state) / 'readiness-SHA256'
        if gated.exists() and gated.read_text().strip() != readiness_digest(args.root):
            check('readiness-regated', True, 'sources changed while queued; readiness gated again', 'readiness')
            readiness_checks(check, args)
        pre = [c for c in checks if c['kind'] == 'preflight' and not c['ok']]
        ready = [c for c in checks if c['kind'] == 'readiness' and not c['ok']]
        return record_preflight(args, checks, EXIT_TIMEOUT if expired else EXIT_PREFLIGHT if pre else EXIT_BLOCKED if ready else EXIT_PASSED)

    for tool in ('go', 'python3', 'openssl', 'docker', 'kind', 'kubectl', 'kustomize', 'curl', 'git'):
        check('tool:' + tool, shutil.which(tool), 'required on PATH')
    check('python>=3.12', sys.version_info >= (3, 12), sys.version.split()[0] + ' (evidence extraction uses the tarfile data filter)')
    check('runtime-mode', RUNTIME in ('colima', 'ci'), 'FLEET_MULTIPLANE_RUNTIME=%s; colima or ci' % RUNTIME)
    if RUNTIME == 'ci':
        # The run adjusts host kernel settings and fills the Docker data root:
        # only a disposable runner, never a workstation's daemon.
        check('ci-runner', os.environ.get('GITHUB_ACTIONS') == 'true' and os.environ.get('RUNNER_ENVIRONMENT') == 'github-hosted',
              'CI mode runs only on a disposable GitHub-hosted runner (GITHUB_ACTIONS=true, RUNNER_ENVIRONMENT=github-hosted)')
    check('runtime-parameter:architecture', ARCH in DOCKER_ARCHITECTURES, 'FLEET_MULTIPLANE_ARCH=%s; arm64 or amd64' % ARCH)
    # KVM runs the amd64 guest natively, so it needs an amd64 runtime.
    accel_ok = ACCEL == 'tcg' or (ACCEL == 'kvm' and ARCH == 'amd64')
    check('accelerator', accel_ok, 'FLEET_MULTIPLANE_ACCEL=%s; tcg, or kvm with an amd64 runtime' % ACCEL)
    check('scenario-group', GROUP in GROUPS, 'FLEET_MULTIPLANE_GROUP=%s; %s' % (GROUP, ', '.join(GROUPS)))

    code, out, _ = capture(['docker', 'context', 'inspect', CONTEXT, '--format', '{{.Endpoints.docker.Host}}'], 20)
    endpoint_ok = endpoint_matches(code, out)
    if not endpoint_ok and RUNTIME == 'colima' and args.bootstrap and shutil.which('colima'):
        # Only start an existing task-owned profile with its saved configuration.
        code, out, err = capture(['colima', 'list', '--json'], 30, cwd='/')
        known = any(json.loads(line).get('name') == PROFILE for line in out.splitlines() if line.strip().startswith('{')) if code == 0 else False
        if known:
            code, _, err = capture(['colima', 'start', '--profile', PROFILE], 600, cwd='/')
            check('bootstrap:colima-start', code == 0, 'started existing profile ' + PROFILE if code == 0 else err.strip()[-300:])
            code, out, _ = capture(['docker', 'context', 'inspect', CONTEXT, '--format', '{{.Endpoints.docker.Host}}'], 20)
            endpoint_ok = endpoint_matches(code, out)
    check('docker-context', endpoint_ok, CONTEXT + (' must point at the runner daemon ' + CI_ENDPOINT if RUNTIME == 'ci' else ' must point at the task-owned Colima profile socket; never fleet-e2e-x86'))

    info = {}
    if endpoint_ok:
        code, out, err = capture(['docker', 'info', '--format', '{{json .}}'], 30)
        if check('docker-reachable', code == 0, ('start the profile: colima start --profile %s (or run with --bootstrap)' % PROFILE if RUNTIME == 'colima' else 'the runner daemon is unreachable') if code else 'reachable'):
            info = json.loads(out)
    if info:
        check('runtime-architecture', info.get('Architecture') in DOCKER_ARCHITECTURES.get(ARCH, ()), '%s; FLEET_MULTIPLANE_ARCH=%s' % (info.get('Architecture'), ARCH))
        check('runtime-memory', int(info.get('MemTotal', 0)) >= 7_800_000_000, '%.2f GiB; 8 GiB required' % (int(info.get('MemTotal', 0)) / 2**30))
        check('runtime-cpus', int(info.get('NCPU', 0)) >= 4, '%s CPUs; 4 required' % info.get('NCPU'))
        if args.checks != 'host':
            contention_checks(check)
        code, out, err = capture(['docker', 'run', '--rm', '--platform', 'linux/amd64', '--entrypoint', 'uname', DEBIAN, '-m'], 300)
        check('amd64-emulation', code == 0 and out.strip() == 'x86_64', 'installer image build needs amd64 container execution' + ('' if code == 0 else ': ' + err.strip()[-200:]))
        limit = vm_inotify()
        opted = os.environ.get('FLEET_MULTIPLANE_INOTIFY') == '1024'
        check('inotify-instances', limit is not None and (limit >= 1024 or opted), 'current %s; requires >=1024 or FLEET_MULTIPLANE_INOTIFY=1024 (reversible task-VM adjustment)' % limit)
        if ACCEL == 'kvm':
            check('kvm-device', vm_exec('test -c /dev/kvm && test -r /dev/kvm && test -w /dev/kvm && echo present') == 'present',
                  'a readable and writable /dev/kvm on the Docker host; no automatic software fallback')

    readiness_checks(check, args)
    pre = [c for c in checks if c['kind'] == 'preflight' and not c['ok']]
    ready = [c for c in checks if c['kind'] == 'readiness' and not c['ok']]
    code = EXIT_PREFLIGHT if pre else EXIT_BLOCKED if ready else EXIT_PASSED
    return record_preflight(args, checks, code)


def endpoint_matches(code, out):
    """Whether the context reaches exactly the selected runtime's daemon."""
    if code != 0:
        return False
    if RUNTIME == 'ci':
        return out.strip() == CI_ENDPOINT
    return RUNTIME == 'colima' and out.strip().endswith('/.colima/%s/docker.sock' % PROFILE)


def vm_exec(command, timeout=30):
    """A read-only command on the Docker host: the Colima VM, or the runner itself in CI mode."""
    if RUNTIME == 'ci':
        code, out, _ = capture(['sh', '-c', command], timeout, cwd='/')
        return out.strip() if code == 0 else None
    if not shutil.which('colima'):
        return None
    code, out, _ = capture(['colima', 'ssh', '--profile', PROFILE, '--', 'sh', '-c', command], timeout, cwd='/')
    return out.strip() if code == 0 else None


def vm_free_bytes():
    out = vm_exec('df -Pk /var/lib/docker | tail -1')
    try:
        return int(out.split()[3]) * 1024
    except (AttributeError, IndexError, ValueError):
        return None


def vm_inotify():
    out = vm_exec('cat /proc/sys/fs/inotify/max_user_instances')
    try:
        return int(out)
    except (TypeError, ValueError):
        return None


# ---------------------------------------------------------------- runtime lock

# One run at a time holds the profile. The lock is a kernel flock on a file
# named for the profile, so it is atomic and the kernel releases it when its
# holder dies: a dead run can never leave the profile locked. Waiters queue in
# arrival order with one ticket each, also flocked, so a dead waiter's ticket
# is recognized and removed. Tests point FLEET_MULTIPLANE_LOCK_DIR elsewhere.
LOCK_DIR = pathlib.Path(os.environ.get('FLEET_MULTIPLANE_LOCK_DIR', '/tmp/fleet-multiplane-lock.' + PROFILE))
LOCK_TIMEOUT = int(os.environ.get('FLEET_MULTIPLANE_LOCK_TIMEOUT', str(4 * 3600)))


def try_flock(fd):
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        return True
    except BlockingIOError:
        return False


def process_started(pid):
    """The process start time, so a reused pid is not mistaken for its owner."""
    code, out, _ = capture(['ps', '-o', 'lstart=', '-p', str(pid)], 10, env=dict(os.environ))
    return out.strip() if code == 0 and out.strip() else None


def owner_alive(pid, started):
    """Whether the owning run still runs: the same process, and not a zombie
    its parent has yet to reap."""
    code, out, _ = capture(['ps', '-o', 'stat=', '-o', 'lstart=', '-p', str(pid)], 10, env=dict(os.environ))
    fields = out.split(None, 1) if code == 0 else []
    return len(fields) == 2 and not fields[0].startswith('Z') and fields[1].strip() == started


def lock_dir():
    """The lock directory, created private. One another user created, or a
    symlink, is refused: it could block or redirect the lock."""
    LOCK_DIR.mkdir(mode=0o700, parents=True, exist_ok=True)
    st = os.lstat(LOCK_DIR)
    if LOCK_DIR.is_symlink() or st.st_uid != os.getuid() or st.st_mode & 0o077:
        raise SystemExit('lock: %s is not a private directory this user owns' % LOCK_DIR)
    (LOCK_DIR / 'queue').mkdir(mode=0o700, exist_ok=True)


def read_holder():
    try:
        return json.loads((LOCK_DIR / 'holder.json').read_text())
    except (OSError, ValueError):
        return None


def live_tickets(mine):
    """Live tickets in arrival order. A ticket nobody holds is a dead waiter's: remove it."""
    live = []
    for t in sorted((LOCK_DIR / 'queue').glob('*.ticket')):
        if t.name == mine.name:
            live.append(t)
            continue
        try:
            fd = os.open(t, os.O_RDONLY)
        except FileNotFoundError:
            continue
        try:
            if try_flock(fd):
                t.unlink(missing_ok=True)
            else:
                live.append(t)
        finally:
            os.close(fd)
    return live


def lock_status(position, waiters, waited, timeout):
    holder = read_holder() or {}
    phase = None
    if holder.get('state'):
        try:
            phase = (pathlib.Path(holder['state']) / 'current-phase').read_text().strip()
        except OSError:
            pass
    since = ''
    if holder.get('acquiredEpoch'):
        since = ', held %dm' % ((time.time() - holder['acquiredEpoch']) // 60)
    held = 'held by pid %s (%s, %s%s%s)' % (holder.get('owner', '?'), holder.get('provider', '?'), holder.get('state', '?'),
                                            ', phase ' + phase if phase else '', since) if holder else 'free'
    return 'lock %s: queue position %d of %d; %s; waited %dm of %dm' % (PROFILE, position, waiters, held, waited // 60, timeout // 60)


def lock(args):
    """Queue for the profile, take the lock, and hand it to a detached holder
    that keeps it until the owning run exits. Exits 0 once held, 4 when the
    bounded wait expires, 1 if the owning run is gone, and 128 plus the
    signal number if stopped while queued."""
    owner_started = process_started(args.owner)
    if owner_started is None:
        print('lock: owner pid %s is not running' % args.owner, file=sys.stderr)
        return EXIT_USAGE
    lock_dir()
    # Under with-lock.sh the wrapper already holds the lock for this run.
    wrapper = os.environ.get('FLEET_MULTIPLANE_LOCK_OWNER')
    holder = read_holder() or {}
    if wrapper and str(holder.get('owner')) == wrapper and owner_alive(int(wrapper), holder.get('ownerStarted')):
        write_json(evidence_dir(args.state) / 'lock.json', {'schemaVersion': 1, 'profile': PROFILE, 'status': 'acquired', 'heldBy': 'with-lock.sh',
                                                            'positionAtQueue': 1, 'waitedSeconds': 0, 'finishedAt': now()})
        print('lock %s: held by with-lock.sh (pid %s)' % (PROFILE, wrapper), file=sys.stderr, flush=True)
        return 0
    ev = evidence_dir(args.state)
    queued = time.time()
    received = []

    def on_signal(signum, _frame):
        # Only the first signal interrupts; later ones arrive during cleanup.
        received.append(signum)
        if len(received) == 1:
            raise Interrupted()
    for sig in INTERRUPT_SIGNALS:
        signal.signal(sig, on_signal)
    record = {'schemaVersion': 1, 'profile': PROFILE, 'queuedAt': now(), 'timeoutSeconds': args.timeout}
    status, line, last_print, ticket, ticket_fd, lock_fd = None, None, 0.0, None, None, None
    tmp = LOCK_DIR / 'queue' / ('.%d.tmp' % os.getpid())
    try:
        # The ticket is flocked before it is visible, so no waiter can see it unheld.
        ticket_fd = os.open(tmp, os.O_RDWR | os.O_CREAT | os.O_TRUNC, 0o600)
        fcntl.flock(ticket_fd, fcntl.LOCK_EX)
        os.write(ticket_fd, json.dumps({'owner': args.owner, 'state': str(args.state)}).encode())
        ticket = LOCK_DIR / 'queue' / ('%020d-%d.ticket' % (time.time_ns(), os.getpid()))
        os.rename(tmp, ticket)
        lock_fd = os.open(LOCK_DIR / 'lock', os.O_RDWR | os.O_CREAT, 0o600)
        while True:
            waited = time.time() - queued
            live = live_tickets(ticket)
            position = live.index(ticket) + 1 if ticket in live else 1
            record.setdefault('positionAtQueue', position)
            if position == 1 and try_flock(lock_fd):
                status = 'acquired'
                break
            if waited >= args.timeout:
                status = 'timeout'
                break
            # A run killed outright leaves this waiter behind: give up its place.
            if not owner_alive(args.owner, owner_started):
                status = 'owner-gone'
                break
            line_now = lock_status(position, len(live), int(waited), args.timeout)
            if line_now != line or time.time() - last_print >= args.status_interval:
                print(line_now, file=sys.stderr, flush=True)
                line, last_print = line_now, time.time()
            time.sleep(args.interval)
    except Interrupted:
        status = 'interrupted'
    for sig in INTERRUPT_SIGNALS:
        signal.signal(sig, signal.SIG_IGN)
    tmp.unlink(missing_ok=True)
    if ticket:
        ticket.unlink(missing_ok=True)
    if ticket_fd is not None:
        os.close(ticket_fd)
    record.update(status=status, waitedSeconds=round(time.time() - queued, 1), finishedAt=now())
    if status != 'acquired':
        if lock_fd is not None:
            os.close(lock_fd)
        write_json(ev / 'lock.json', record)
        print('lock %s: %s after %dm; no resources were created' % (
            PROFILE, {'timeout': 'wait expired', 'owner-gone': 'owning run gone'}.get(status, 'stopped while queued'), record['waitedSeconds'] // 60),
            file=sys.stderr, flush=True)
        return {'timeout': EXIT_TIMEOUT, 'owner-gone': EXIT_FAILED}.get(status) or 128 + received[0]
    record['acquiredAt'] = record['finishedAt']
    holder = {'owner': args.owner, 'ownerStarted': owner_started, 'state': str(args.state), 'acquiredEpoch': time.time(),
              'acquiredAt': record['acquiredAt'], 'provider': PROVIDER}
    write_json(LOCK_DIR / 'holder.json', holder)
    write_json(ev / 'lock.json', record)
    if os.fork() == 0:
        # The holder: detached from the run's session and output, deaf to the
        # signals the run forwards, it keeps the inherited flock until the
        # owning run has exited and finished its own cleanup.
        os.setsid()
        # Its own pid, so it can be stopped by the pid it recorded, never by name.
        write_json(LOCK_DIR / 'holder.json', dict(holder, holderPid=os.getpid()))
        null = os.open(os.devnull, os.O_RDWR)
        for fd in (0, 1, 2):
            os.dup2(null, fd)
        while owner_alive(args.owner, owner_started):
            time.sleep(1)
        if (read_holder() or {}).get('owner') == args.owner:
            (LOCK_DIR / 'holder.json').unlink(missing_ok=True)
        os._exit(0)
    os.close(lock_fd)
    print('lock %s: acquired after %dm' % (PROFILE, record['waitedSeconds'] // 60), file=sys.stderr, flush=True)
    return 0


# ---------------------------------------------------------------- resume

# Each suite's script and how its phase helpers name phases.
SUITE_SCRIPTS = {('acceptance', 'libvirt'): 'acceptance.sh', ('acceptance', 'redfish'): 'acceptance-redfish.sh',
                 ('flux-qualification', 'libvirt'): 'flux-qualification.sh', ('flux-qualification', 'redfish'): 'flux-qualification.sh'}
HELPER_PREFIX = {'ph': '', 'step': '', 'flux': 'flux-', 'rf': 'redfish-'}
RESUMABLE = ('failed', 'timeout', 'interrupted')


def suite_phases(suite, provider, root=None):
    script = (pathlib.Path(root) if root else pathlib.Path(__file__).resolve().parent) / SUITE_SCRIPTS[(suite, provider)]
    names = []
    for line in script.read_text().splitlines():
        m = re.match(r'^(ph|step|flux|rf) ([a-z0-9-]+) ', line.lstrip())
        if m:
            names.append(HELPER_PREFIX[m.group(1)] + m.group(2))
    return names


def find_state(target):
    if re.match(r'^fleet-mp-[a-f0-9]{8}$', target):
        for state in (d for r in state_roots() for d in r.glob('fleet-multiplane.*')):
            try:
                if (state / 'prefix').read_text().strip() == target:
                    return state
            except OSError:
                continue
        return None
    state = pathlib.Path(target)
    return state if (state / 'prefix').exists() else None


def resume_plan(args):
    """Prepare a failed run's retained state to be resumed at one of its suite's
    phases. Prints the state directory and the phase. The earlier attempts'
    phase records and results are kept beside the new ones."""
    def refuse(message):
        print('resume: ' + message, file=sys.stderr)
        return EXIT_USAGE
    state = find_state(args.target)
    if state is None:
        return refuse('no retained run state for %s' % args.target)
    prefix = (state / 'prefix').read_text().strip()
    if not re.match(r'^fleet-mp-[a-f0-9]{8}$', prefix):
        return refuse('unexpected prefix in %s' % state)
    ev = state / 'evidence'
    # result.json is the run's last act, so its presence means the run ended.
    if not (ev / 'result.json').exists():
        return refuse('%s has no result: the run is still going, or was killed before it could stop its containers' % state)
    previous = json.loads((ev / 'result.json').read_text())
    # An earlier resume that did not complete leaves the run resumable, even
    # when it stopped before the suite: in preflight, queued for the lock, or
    # restarting the topology. Its phase is the default again.
    earlier = previous.get('resumed') if previous['status'] != 'resumed' else None
    if previous['status'] not in RESUMABLE and not earlier:
        return refuse('%s ended %s; only a failed, timed-out or interrupted run can be resumed' % (state, previous['status']))
    suite = (state / 'suite').read_text().strip() if (state / 'suite').exists() else 'acceptance'
    provider = (state / 'site-provider').read_text().strip()
    if (suite, provider) not in SUITE_SCRIPTS or previous.get('group', 'all') != 'all' or GROUP != 'all' or RUNTIME != 'colima':
        return refuse('resume supports only unsharded local runs')
    if ((state / 'lab-dhcp').exists() and (state / 'lab-dhcp').read_text().strip() != 'static' or
            (state / 'media').exists() and (state / 'media').read_text().strip() != '0' or
            any(str(p.get('name', '')).startswith('media-') for p in previous.get('phases', []))):
        return refuse('start a fresh run for virtual media or synchronized DHCP')
    runtime = json.loads((ev / 'preflight.json').read_text()).get('runtime', {}) if (ev / 'preflight.json').exists() else {}
    if runtime and runtime != {'mode': RUNTIME, 'dockerContext': CONTEXT, 'architecture': ARCH, 'accelerator': ACCEL}:
        return refuse('retained runtime differs from this one')
    names = suite_phases(suite, provider)
    phase_name = args.phase or previous.get('failedPhase')
    if not args.phase and earlier and phase_name not in names:
        phase_name = earlier['from']
    if phase_name not in names:
        return refuse('%s is not a phase of the %s suite; a run that failed before the suite started cannot be resumed, so start a fresh run' % (phase_name, suite))
    if not (state / 'fleet-multiplane-host').exists() or not (state / 'acceptance.json').exists():
        return refuse('%s no longer holds its credentials and binaries' % state)
    attempt = 1 + sum(1 for _ in ev.glob('resume-*.json'))
    for name in ('phases.jsonl', 'result.json', 'failure-snapshot.json'):
        if (ev / name).exists():
            (ev / name).replace(ev / name.replace('.', '-attempt%d.' % (attempt - 1), 1))
    for name in ('current-phase', 'completed', 'skip-until'):
        (state / name).unlink(missing_ok=True)
    # The Go sources the original run's readiness gate covered and its
    # binaries came from, kept once: each attempt's preflight rewrites the
    # gate's own record with the sources it gated.
    kept = state / 'readiness-original-SHA256'
    if not kept.exists() and (state / 'readiness-SHA256').exists():
        kept.write_text((state / 'readiness-SHA256').read_text())
    original = kept.read_text().strip() if kept.exists() else None
    record = {'attempt': attempt, 'from': phase_name, 'resumedAt': now(), 'previousStatus': previous['status'],
              'previousFailedPhase': previous.get('failedPhase'), 'binariesFromOriginalRun': True, 'binarySourceChanged': None if original is None else original != readiness_digest('.')}
    write_json(ev / ('resume-%d.json' % attempt), record)
    write_json(state / 'resume.json', record)
    if record['binarySourceChanged']:
        print('resume: Go sources changed since this run built its binaries and site image; the resumed run tests the original binaries',
              file=sys.stderr)
    print(state)
    print(phase_name)
    return 0


# ---------------------------------------------------------------- cleanup

CLEANUP_AGE_HOURS = float(os.environ.get('FLEET_MULTIPLANE_CLEANUP_AGE_HOURS', '12'))
STATE_NAME = re.compile(r'^fleet-multiplane\.[A-Za-z0-9]{6}$')
PREFIX = re.compile(r'^fleet-mp-[a-f0-9]{8}')


def protected_states():
    """State directories cleanup never touches: the lock holder's, every
    queued run's, and any a live process names."""
    held = {(read_holder() or {}).get('state')}
    for t in (LOCK_DIR / 'queue').glob('*.ticket'):
        try:
            held.add(json.loads(t.read_text()).get('state'))
        except (OSError, ValueError):
            pass
    return {pathlib.Path(h).resolve() for h in held if h}


def container_records():
    """Every fleet-mp container: name, state and when it stopped. None when
    Docker cannot be read, so nothing that depends on it is removed."""
    code, out, _ = capture(['docker', 'ps', '-a', '--filter', 'name=^fleet-mp-', '--format', '{{.Names}}'], 30)
    if code != 0:
        return None
    records = []
    for name in (n for n in out.split() if PREFIX.match(n)):
        # One at a time: a container removed meanwhile is simply gone.
        code, line, err = capture(['docker', 'inspect', '--format', '{{.Name}}\t{{.State.Status}}\t{{.State.FinishedAt}}', name], 30)
        if code != 0:
            if 'No such' in err:
                continue
            return None
        cname, status, finished = line.strip().split('\t')
        records.append({'name': cname.lstrip('/'), 'state': status, 'finishedAt': finished})
    return records


# A state being removed is renamed out of every search first.
TOMBSTONE = '.fleet-multiplane-removing.'


def verified_run(state):
    try:
        evidence = state / 'evidence'
        result = json.loads((evidence / 'result.json').read_text())
        return (result.get('status') == 'passed' and result.get('exitCode') == 0 and
                result.get('custody') == 'released and verified' and not result.get('resumed') and
                not any(evidence.glob('failure-snapshot*.json')) and
                json.loads((evidence / 'summary.json').read_text()).get('acceptance') == 'evidence-verified')
    except (OSError, ValueError, AttributeError):
        return False


def removable(d, age, protected):
    """Why a finished run's state must be kept, or None if it may go."""
    result = d / 'evidence' / 'result.json'
    if d.resolve() in protected:
        return 'holds or waits for the lock'
    if not result.exists():
        return 'no result: still going, being resumed, or killed before it stopped'
    if (d / 'resume.json').exists() and (d / 'resume.json').stat().st_mtime > result.stat().st_mtime:
        return 'being resumed'
    if not verified_run(d):
        return 'unverified result or retained failure evidence'
    if time.time() - result.stat().st_mtime < age:
        return 'finished less than %gh ago' % (age / 3600)
    try:
        prefix = (d / 'prefix').read_text().strip()
    except OSError:
        prefix = None
    if prefix and live_run(prefix):
        return 'a live process names it'
    return None


def cleanup(args):
    """Remove what finished runs left behind once it is older than the age:
    their stopped containers and image tags, then their state directories.
    Never a run that holds or waits for the lock, one being resumed, one a
    live process names, one with no result, or one with any running
    container; and nothing that needs Docker when Docker cannot be read."""
    age = args.max_age_hours * 3600
    containers = container_records()
    removed, kept = [], []

    def keep(what, why):
        kept.append({'what': what, 'why': why})

    def prefix_of(d):
        try:
            return (d / 'prefix').read_text().strip()
        except OSError:
            return None
    by_prefix = {}
    for c in containers or []:
        by_prefix.setdefault(PREFIX.match(c['name']).group(0), []).append(c)
    states, tombstones, unreadable = [], [], False
    for root in state_roots():
        for d in sorted(root.glob('fleet-multiplane.*')) + sorted(root.glob(TOMBSTONE + '*')):
            if not d.is_dir() or d.is_symlink():
                continue
            name = 'fleet-multiplane.' + d.name[len(TOMBSTONE):] if d.name.startswith(TOMBSTONE) else d.name
            if not STATE_NAME.match(name):
                continue
            if d.stat().st_uid != os.getuid() or (d / 'prefix').exists() and prefix_of(d) is None:
                unreadable = True
                continue
            (tombstones if d.name.startswith(TOMBSTONE) else states).append(d)
    owned = {prefix_of(d) for d in states + tombstones} - {None}

    def remove(tomb, record):
        """Tear down a tombstoned run's exact resources, then delete it."""
        prefix = prefix_of(tomb)
        mine = by_prefix.get(prefix, []) if prefix else []
        if mine:
            code, _, err = capture(['bash', 'hack/multiplane/teardown.sh', str(tomb)], 900, cwd=args.root)
            if code != 0:
                keep(tomb.name, 'teardown failed: ' + err.strip()[-200:])
                return False
        elif prefix:
            # No containers, but a coordinator may outlive its run.
            code, _, err = capture(['bash', 'hack/multiplane/coordinator.sh', 'stop', str(tomb)], 60, cwd=args.root)
            if code != 0:
                keep(tomb.name, 'coordinator stop failed: ' + err.strip()[-200:])
                return False
        try:
            shutil.rmtree(tomb)
        except OSError as e:
            keep(tomb.name, 'delete failed: %s' % e)
            return False
        removed.append(dict(record, prefix=prefix, containers=len(mine)))
        return True

    budget = args.max_teardowns
    if containers is None:
        keep('all runs', 'docker unavailable')
    else:
        # An earlier cleanup that stopped part way finishes first.
        for tomb in tombstones:
            if not verified_run(tomb) or any(c['state'] not in ('exited', 'dead') for c in by_prefix.get(prefix_of(tomb), [])):
                keep(tomb.name, 'unverified removal; inspect manually')
            elif not args.dry_run:
                remove(tomb, {'state': 'fleet-multiplane.' + tomb.name[len(TOMBSTONE):], 'resumedCleanup': True})
        protected = protected_states()
        for d in states:
            prefix = prefix_of(d)
            why = removable(d, age, protected)
            mine = by_prefix.get(prefix, []) if prefix else []
            if not why and any(c['state'] not in ('exited', 'dead') for c in mine):
                why = 'a container is still running'
            if not why and mine and budget <= 0:
                why = 'teardown budget for this cleanup spent'
            if why:
                keep(d.name, why)
                continue
            result = json.loads((d / 'evidence' / 'result.json').read_text())
            record = {'state': d.name, 'status': result.get('status'), 'failedPhase': result.get('failedPhase')}
            if args.dry_run:
                removed.append(dict(record, prefix=prefix, containers=len(mine), dryRun=True))
                continue
            # Check again just before acting, then move the state where no
            # search finds it, so a resume cannot pick it up mid-removal.
            why = removable(d, age, protected_states())
            if why:
                keep(d.name, why)
                continue
            tomb = d.parent / (TOMBSTONE + d.name[len('fleet-multiplane.'):])
            d.rename(tomb)
            if mine:
                budget -= 1
            remove(tomb, record)
        # Stopped containers whose run state is gone, unless a state could not be read.
        for prefix, mine in sorted(by_prefix.items()):
            if prefix in owned:
                continue
            keep(prefix, 'a state directory could not be read' if unreadable else 'no retained state proves release')
    record = {'observedAt': now(), 'maxAgeHours': args.max_age_hours, 'dryRun': args.dry_run, 'removed': removed, 'kept': kept}
    if args.state:
        write_json(evidence_dir(args.state) / 'cleanup.json', record)
    print('cleanup: removed %d finished runs older than %gh%s; kept %d' % (len(removed), args.max_age_hours, ' (dry run)' if args.dry_run else '', len(kept)),
          file=sys.stderr, flush=True)
    if args.verbose:
        print(json.dumps(record, indent=2, sort_keys=True))
    return 0


# ---------------------------------------------------------------- phases

def phase(args):
    """Run one bounded phase, keep its full output private, record a sanitized entry."""
    state = pathlib.Path(args.state)
    logs = state / 'logs'
    logs.mkdir(mode=0o700, exist_ok=True)
    log = logs / (args.name + '.log')
    started = time.monotonic()
    # A resumed run skips the suite's phases before the one it resumes from.
    skip = state / 'skip-until'
    if skip.exists():
        target = skip.read_text().strip()
        if args.name != target:
            print('--- %s skipped: resumed from %s' % (args.name, target), flush=True)
            with open(evidence_dir(state) / 'phases.jsonl', 'a') as f:
                f.write(json.dumps({'name': args.name, 'status': 'skipped', 'resumedFrom': target, 'startedAt': now()}, sort_keys=True) + '\n')
            return 0
        skip.unlink()
    record = {'name': args.name, 'startedAt': now(), 'timeoutSeconds': args.timeout}
    print('==> %s (bound %ss)' % (args.name, args.timeout), flush=True)
    # A signal stops the phase's command and records the phase interrupted.
    received = []

    def on_signal(signum, _frame):
        received.append(signum)
        raise Interrupted()
    for sig in INTERRUPT_SIGNALS:
        signal.signal(sig, on_signal)
    (state / 'current-phase').write_text(args.name + '\n')
    with open(log, 'ab') as out, open(state / 'phases.log', 'ab') as markers:
        p = subprocess.Popen(args.command, stdout=subprocess.PIPE, stderr=out, start_new_session=True)
        try:
            deadline = started + args.timeout
            timed_out = False
            import selectors
            sel = selectors.DefaultSelector()
            os.set_blocking(p.stdout.fileno(), False)
            sel.register(p.stdout, selectors.EVENT_READ)
            eof = False
            while True:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    timed_out = True
                    break
                if eof:
                    try:
                        p.wait(timeout=remaining)
                    except subprocess.TimeoutExpired:
                        timed_out = True
                    break
                if sel.select(timeout=min(remaining, 1.0)):
                    line = os.read(p.stdout.fileno(), 65536)
                    if not line:
                        sel.unregister(p.stdout)
                        eof = True
                        continue
                    out.write(line)
                    markers.write(line)
                    out.flush()
                    markers.flush()
                    if args.echo:
                        sys.stdout.write(''.join('    ' + l for l in line.decode(errors='replace').splitlines(True)))
                        sys.stdout.flush()
            sel.close()
            p.stdout.close()
            if timed_out:
                terminate(p)
            code = p.wait(timeout=5)
        except Interrupted:
            for sig in INTERRUPT_SIGNALS:
                signal.signal(sig, signal.SIG_IGN)
            terminate(p)
            p.stdout.close()
            code = 128 + received[0]
    record['durationSeconds'] = round(time.monotonic() - started, 1)
    record['finishedAt'] = now()
    if received:
        record.update(status='interrupted', exitCode=code)
    elif timed_out:
        record.update(status='timeout', exitCode=EXIT_TIMEOUT)
    else:
        record.update(status='passed' if code == 0 else 'blocked' if code == EXIT_BLOCKED else 'failed', exitCode=code)
    with open(evidence_dir(state) / 'phases.jsonl', 'a') as f:
        f.write(json.dumps(record, sort_keys=True) + '\n')
    (state / 'current-phase').unlink(missing_ok=True)
    if record['status'] != 'passed':
        print('<== %s %s (exit %s); private log: %s' % (args.name, record['status'], record['exitCode'], log), flush=True)
        tail = log.read_bytes()[-1500:].decode(errors='replace')
        print('\n'.join('    ' + l for l in tail.splitlines()[-15:]), flush=True)
    if received:
        return code
    return EXIT_TIMEOUT if timed_out else (0 if code == 0 else EXIT_BLOCKED if code == EXIT_BLOCKED else EXIT_FAILED)


def terminate(p):
    for sig, wait in ((signal.SIGTERM, 15), (signal.SIGKILL, 5)):
        try:
            os.killpg(p.pid, sig)
        except ProcessLookupError:
            return
        try:
            p.wait(wait)
            # The group may still contain children after its leader exits.
            try:
                os.killpg(p.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            return
        except subprocess.TimeoutExpired:
            continue


# ---------------------------------------------------------------- provider observation

LIBVIRT_URI = 'qemu:///system?socket=/run/fleet-libvirt/libvirt-sock'


def runtime_exec(state, *command, timeout=20):
    """Run a read-only command in the site VM runtime Pod through the cell API."""
    kubeconfig = str(pathlib.Path(state) / 'cell-admin.yaml')
    return capture(['kubectl', '--kubeconfig', kubeconfig, '--request-timeout=15s', '-n', 'fleet-site', 'exec',
                    'deploy/fleet-site-runtime', '-c', 'libvirt', '--', *command], timeout)


def read_site_store(run):
    """The Device's site store state and its stored results, or (None, []).
    run(*command) runs a read-only command in the runtime Pod and returns
    (exit code, stdout)."""
    code, out = run('cat', STATE_PATH)
    if code != 0:
        return None, []
    store = json.loads(out)
    code, out = run('sh', '-c', 'for f in %s/*.json; do [ -f "$f" ] && cat "$f" && echo; done; true' % RESULTS_DIR)
    return store, [json.loads(l) for l in out.splitlines() if l.strip()] if code == 0 else []


def site_store(state):
    return read_site_store(lambda *command: runtime_exec(state, *command)[:2])


def journal(state):
    store, results = site_store(state)
    return None if store is None else sanitized_operations(store, results)


def domains(state):
    # Running domains only; Redfish lab targets stay defined while powered off.
    code, out, _ = runtime_exec(state, 'virsh', '--connect', LIBVIRT_URI, 'list', '--name')
    return out.split() if code == 0 else None


def key(operation_uid):
    """An operation's 16-character key in domain, disk and boot evidence names."""
    return hashlib.sha256(operation_uid.encode()).hexdigest()[:16]


def domain_name(operation_uid):
    return 'fleet-local-' + key(operation_uid)


def operation_kind(steps):
    return 'DeviceWipe' if any(s == 'wipe' or s.startswith('wipe-') for s in steps) else 'DeviceInstallation'


def operation_key(kind, name, fence):
    """The site's key for one admission of an operation, as
    custody.OperationKey builds it: no object UID is in any spec."""
    key = '%s.%s.%d' % (kind.lower(), name, fence)
    if len(key) <= 128:
        return key
    return '%s.%s.%d' % (kind.lower(), hashlib.sha256(name.encode()).hexdigest()[:32], fence)


def provider_key(item):
    """A provider-project operation's site key, from its admitted fence."""
    return operation_key(item['kind'], item['metadata']['name'], item.get('status', {}).get('fence', 0))


def is_commissioning(operation):
    """Whether a site key is a DeviceCommissioning's. The commission phase
    runs before any allocation and records its own evidence, so the install
    and wipe evidence leaves it out."""
    return operation.startswith('devicecommissioning.')


def sanitized_operations(store, results=(), redfish=None):
    """Each journaled install or wipe in admission order: its site key, fence,
    kind (from its step names), steps with their states, and its stored
    result phase. Step payloads are never read out. Commissionings are left
    out; commissionings() returns them."""
    redfish = PROVIDER == 'redfish' if redfish is None else redfish
    ops = {}
    for e in (store or {}).get('journal') or []:
        if is_commissioning(e['operation']):
            continue
        o = ops.setdefault(e['operation'], {'operation': e['operation'], 'fence': e['fence'], 'steps': []})
        o['steps'].append([e['step'], e['state']])
    phases = {(operation_key(r['result']['operation']['kind'], r['result']['operation']['name'], r['result']['fence']), r['result']['fence']): r['result'].get('phase') for r in results}
    out = []
    for o in ops.values():
        kind = operation_kind([n for n, _ in o['steps']])
        o.update(kind=kind, stage=o['steps'][-1][0], stageState=o['steps'][-1][1],
                 done=any(n in FINAL_STEPS[kind] and st == 'Done' for n, st in o['steps']),
                 phase=phases.get((o['operation'], o['fence'])), domain=LAB_DOMAIN if redfish else domain_name(o['operation']))
        out.append(o)
    return out


def commissionings(store):
    """Each journaled commissioning: its site key, fence and steps."""
    ops = {}
    for e in (store or {}).get('journal') or []:
        if is_commissioning(e['operation']):
            o = ops.setdefault(e['operation'], {'operation': e['operation'], 'fence': e['fence'], 'steps': []})
            o['steps'].append([e['step'], e['state']])
    return list(ops.values())


def commission_digest(store, boot):
    """The one finished commissioning in a site store, with digests of its
    journal entries (times and payloads included) and of its boot record,
    or an error. boot(operation) returns the parsed boot record, or None. A
    replay that sent anything would journal a step or touch the record."""
    found = commissionings(store)
    if len(found) != 1 or ['burnin-disk-removed', 'Done'] not in found[0]['steps']:
        return None, 'expected one finished commissioning, got %s' % found
    c = found[0]
    entries = [e for e in (store or {}).get('journal') or [] if e['operation'] == c['operation']]
    record = boot(c['operation'])
    if not record:
        return None, 'the commissioning has no boot record'
    return dict(c, journalSHA256=hashlib.sha256(json.dumps(entries, sort_keys=True).encode()).hexdigest(),
                bootRecordSHA256=hashlib.sha256(json.dumps(record, sort_keys=True).encode()).hexdigest()), None


def boot_record_path(operation):
    """Where the local VM site stores an operation's boot admission."""
    return device_dir() + '/vmboot/' + key(operation) + '.json'


def commission_mark(args):
    """After the local VM commission phase: record the commissioning's journal
    and boot record, so the evidence phase can prove the Job kro recreates
    for it later changed neither."""
    store, _ = site_store(args.state)

    def boot(operation):
        code, out, _ = runtime_exec(args.state, 'sh', '-c', "cat '%s' 2>/dev/null || true" % boot_record_path(operation))
        return json.loads(out) if code == 0 and out.strip() else None
    mark, error = commission_digest(store, boot)
    if error:
        print(json.dumps({'error': error}))
        return EXIT_FAILED
    write_json(pathlib.Path(args.state) / 'commission.json', mark)
    write_json(evidence_dir(args.state) / 'commission.json', mark)
    print('commission-mark: one finished commissioning; its journal and boot record are recorded')
    return 0


def past_installer(op):
    """Whether an install verified its installer phase or began its disk phase."""
    return any(n == 'installer-verified' or n.startswith('disk-') for n, _ in op['steps'])


def custody(state):
    """The provider project's custody, operations and allocations."""
    config = pathlib.Path(state) / 'provider' / 'bootstrap-project.json'
    code, out, err = capture(['kubectl', '--kubeconfig', str(config), '--request-timeout=15s', '-n', 'fleet-provider', 'get', ','.join(CUSTODY_KINDS), '-o', 'json'], 30)
    if code != 0:
        raise SystemExit('provider custody unreadable: ' + err.strip()[-200:])
    return json.loads(out)['items']


def custody_digest(state):
    """Count and digest of the custody facts: spec, phase and fence of each record."""
    rows = sorted((i['kind'], i['metadata']['name'], i['metadata']['uid'], json.dumps(i.get('spec'), sort_keys=True),
                   i.get('status', {}).get('phase'), i.get('status', {}).get('fence')) for i in custody(state))
    return len(rows), hashlib.sha256(json.dumps(rows).encode()).hexdigest()


def wait_stage(args):
    """Wait until exactly one install is in args.stage with its domain running."""
    deadline = time.monotonic() + args.timeout
    last = None
    while time.monotonic() < deadline:
        installs = [o for o in journal(args.state) or [] if o['kind'] == 'DeviceInstallation']
        running = domains(args.state) or []
        last = {'installs': installs, 'runningDomains': len(running)}
        if len(installs) > 1:
            print(json.dumps({'error': 'more than one install operation', **last}))
            return EXIT_FAILED
        if installs and past_installer(installs[0]):
            print(json.dumps({'error': 'installer completed before the interrupt window', **last}))
            return EXIT_FAILED
        if installs and installs[0]['stage'] == args.stage and installs[0]['domain'] in running:
            print(json.dumps({'observedAt': now(), 'operation': installs[0], 'domainRunning': True}))
            return 0
        time.sleep(args.interval)
    print(json.dumps({'error': 'stage not observed before deadline', **(last or {})}))
    return EXIT_TIMEOUT


def journal_cmd(args):
    print(json.dumps(journal(args.state) or [], sort_keys=True))
    return 0


def custody_cmd(args):
    print('%d %s' % custody_digest(args.state))
    return 0


# ---------------------------------------------------------------- secrets and result

TOKEN = re.compile(r'''["']?\b(?:token|client-key-data)["']?\s*:\s*["']?([A-Za-z0-9+/=._-]{16,})''')


def secrets(state):
    state = pathlib.Path(state)
    found = set()
    for p in state.rglob('*'):
        if not p.is_file() or 'evidence' in p.relative_to(state).parts or p.stat().st_size > 4 << 20:
            continue
        try:
            text = p.read_text(errors='ignore')
        except OSError:
            continue
        if p.suffix == '.token':
            found.add(text.strip())
        if p.name == 'tokens.csv':
            found.update(line.split(',')[0] for line in text.splitlines() if line.count(',') >= 2)
        for m in TOKEN.finditer(text):
            found.add(m.group(1))
        # Copied site store boot admissions carry the one-time boot capability.
        if p.suffix == '.json' and p.parent.name in ('vmboot', 'boot'):
            try:
                found.add(json.loads(text).get('token') or '')
            except (ValueError, AttributeError):
                pass
        # A copied rendered config medium carries its URL capability.
        if p.suffix == '.json' and p.parent.name == 'mediacfg':
            try:
                found.add(json.loads(text).get('capability') or '')
            except (ValueError, AttributeError):
                pass
        for m in re.finditer(r'-----BEGIN [A-Z ]*PRIVATE KEY-----[^-]+', text):
            found.add(m.group(0)[40:100])
    return {s for s in found if s and len(s) >= 16}


def scan(args):
    values = secrets(args.state) | set(args.extra or [])
    leaked = []
    ev = evidence_dir(args.state)
    for p in ev.rglob('*'):
        if p.is_file():
            data = p.read_bytes()
            if any(v.encode() in data for v in values):
                leaked.append(p)
    if leaked:
        # Redact the matching file itself, wherever it is under evidence/.
        for path in leaked:
            path.write_text('{"redacted":"secret scan matched; see private state"}\n')
        print('secret scan matched and redacted: ' + ', '.join(sorted(str(p.relative_to(ev)) for p in leaked)), file=sys.stderr)
        return EXIT_FAILED
    print('secret scan: %d evidence files clean against %d retained secrets' % (sum(1 for p in evidence_dir(args.state).rglob('*') if p.is_file()), len(values)))
    return 0


def result(args):
    state = pathlib.Path(args.state)
    ev = evidence_dir(state)
    phases = []
    if (ev / 'phases.jsonl').exists():
        phases = [json.loads(l) for l in (ev / 'phases.jsonl').read_text().splitlines() if l.strip()]
    prefix = (state / 'prefix').read_text().strip() if (state / 'prefix').exists() else None
    suite = (state / 'suite').read_text().strip() if (state / 'suite').exists() else None
    retained = []
    if prefix:
        code, out, _ = capture(['docker', 'ps', '-a', '--filter', 'name=^' + prefix + '-', '--format', '{{.Names}}\t{{.State}}'], 30)
        retained = [dict(zip(('name', 'state'), l.split('\t'))) for l in out.splitlines() if code == 0 and l.strip()]
    code = args.exit_code
    status = STATUS_BY_EXIT.get(code, 'interrupted' if code in [128 + s for s in INTERRUPT_SIGNALS] else 'failed')
    # Exit 0 is a pass only if run.sh reached its last line.
    if code == EXIT_PASSED:
        if (state / COMPLETED).exists():
            status = 'passed'
        elif (state / PREFLIGHT_COMPLETED).exists():
            status = 'preflight-passed'
        else:
            status, code = 'interrupted', EXIT_FAILED
    failed = next((p for p in phases if p['status'] not in ('passed', 'skipped')), None)
    running = state / 'current-phase'
    if failed is None and status != 'passed' and running.exists():
        failed = {'name': running.read_text().strip()}
    lock_record = json.loads((ev / 'lock.json').read_text()) if (ev / 'lock.json').exists() else None
    # A resumed run reran only some phases over a retained topology: even when
    # it completes, it is never an acceptance pass.
    resumed = json.loads((state / 'resume.json').read_text()) if (state / 'resume.json').exists() else None
    if resumed and status == 'passed':
        status, code = 'resumed', EXIT_RESUMED
    if failed is None and lock_record and lock_record['status'] != 'acquired':
        failed = {'name': 'runtime-lock'}
    summary = ev / 'summary.json'
    value = {'schemaVersion': 1, 'observedAt': now(), 'status': status, 'exitCode': code, 'prefix': prefix, 'group': GROUP, 'suite': suite,
             'failedPhase': failed['name'] if failed else None, 'phases': phases,
             'resumed': resumed,
             'runtimeLock': {k: lock_record.get(k) for k in ('status', 'positionAtQueue', 'waitedSeconds')} if lock_record else None, 'retainedContainers': retained,
             'stateDirectory': str(state), 'evidenceDirectory': str(ev),
             'summary': 'summary.json' if summary.exists() and status == 'passed' else None,
             'custody': ('released and verified' if GROUP != 'flux' else 'allocated at teardown; this group runs no release') if status == 'passed'
             else 'unverified: a resumed run skipped earlier phases; not release or acceptance evidence' if status == 'resumed' else 'Unknown: inspect private state before any cleanup',
             'productionAuthority': False}
    write_json(ev / 'result.json', value)
    print('RESULT %s suite=%s exit=%s evidence=%s' % (status, suite, code, ev / 'result.json'))
    # run.sh exits with this code, so only a completed run exits 0.
    return code


def verify(args):
    """Whether a recorded result counts as a pass: status passed, every phase
    passed, and the run reached teardown. A killed, timed-out or interrupted
    run never does, whatever its exit code."""
    path = evidence_dir(args.state) / 'result.json'
    try:
        value = json.loads(path.read_text())
    except (OSError, ValueError):
        print('VERIFY failed: no readable result.json')
        return EXIT_FAILED
    phases = value.get('phases') or []
    problems = []
    if value.get('status') != 'passed' or value.get('exitCode') != EXIT_PASSED:
        problems.append('status %s exit %s' % (value.get('status'), value.get('exitCode')))
    problems += ['phase %s %s' % (p.get('name'), p.get('status')) for p in phases if p.get('status') != 'passed']
    if not any(p.get('name') == 'teardown' and p.get('status') == 'passed' for p in phases):
        problems.append('teardown did not pass')
    if value.get('retainedContainers'):
        problems.append('retained containers: %d' % len(value['retainedContainers']))
    if args.group and value.get('group') != args.group:
        problems.append('scenario group %s, expected %s' % (value.get('group'), args.group))
    print('VERIFY %s phases=%d%s' % ('failed' if problems else 'passed', len(phases), (': ' + '; '.join(problems[:8])) if problems else ''))
    return EXIT_FAILED if problems else EXIT_PASSED


def main():
    p = argparse.ArgumentParser()
    sub = p.add_subparsers(dest='cmd', required=True)
    s = sub.add_parser('preflight')
    s.add_argument('--state', required=True)
    s.add_argument('--root', default='.')
    s.add_argument('--bootstrap', action='store_true')
    s.add_argument('--skip-tests', action='store_true')
    s.add_argument('--checks', choices=('all', 'host', 'contention'), default='all')
    s.add_argument('--wait', type=int, default=0, help='contention: seconds to wait for a live run without the lock')
    s.add_argument('--allow-prefix', help="contention: a resumed run's own retained containers")
    s = sub.add_parser('cleanup')
    s.add_argument('--state', help='the run doing the cleanup, to record it in its evidence')
    s.add_argument('--root', default='.')
    s.add_argument('--max-age-hours', type=float, default=CLEANUP_AGE_HOURS)
    s.add_argument('--dry-run', action='store_true')
    s.add_argument('--max-teardowns', type=int, default=int(os.environ.get('FLEET_MULTIPLANE_CLEANUP_MAX_TEARDOWNS', '2')),
                   help='bound on teardowns per cleanup, so a backlog cannot hold the lock long')
    s.add_argument('--verbose', action='store_true')
    s = sub.add_parser('resume-plan')
    s.add_argument('--target', required=True)
    s.add_argument('--from', dest='phase')
    s = sub.add_parser('lock')
    s.add_argument('--state', required=True)
    s.add_argument('--owner', type=int, required=True)
    s.add_argument('--timeout', type=int, default=LOCK_TIMEOUT)
    s.add_argument('--interval', type=float, default=2.0)
    s.add_argument('--status-interval', type=float, default=60.0)
    s = sub.add_parser('phase')
    s.add_argument('--state', required=True)
    s.add_argument('--name', required=True)
    s.add_argument('--timeout', type=int, required=True)
    s.add_argument('--echo', action='store_true')
    s.add_argument('command', nargs=argparse.REMAINDER)
    s = sub.add_parser('wait-stage')
    s.add_argument('--state', required=True)
    s.add_argument('--stage', required=True)
    s.add_argument('--timeout', type=int, default=900)
    s.add_argument('--interval', type=float, default=1.0)
    s = sub.add_parser('journal')
    s.add_argument('--state', required=True)
    s = sub.add_parser('custody-digest')
    s.add_argument('--state', required=True)
    s = sub.add_parser('commission-mark')
    s.add_argument('--state', required=True)
    s = sub.add_parser('scan')
    s.add_argument('--state', required=True)
    s.add_argument('--extra', nargs='*')
    s = sub.add_parser('result')
    s.add_argument('--state', required=True)
    s.add_argument('--exit-code', type=int, required=True)
    s = sub.add_parser('verify')
    s.add_argument('--state', required=True)
    s.add_argument('--group', choices=GROUPS, help='the scenario group the run must have recorded')
    a = p.parse_args()
    if a.cmd == 'phase':
        if a.command[:1] == ['--']:
            a.command = a.command[1:]
        if not a.command or not re.match(r'^[a-z0-9-]+$', a.name):
            return EXIT_USAGE
    return {'preflight': preflight, 'lock': lock, 'cleanup': cleanup, 'resume-plan': resume_plan, 'phase': phase, 'wait-stage': wait_stage, 'journal': journal_cmd, 'custody-digest': custody_cmd,
            'commission-mark': commission_mark, 'scan': scan, 'result': result, 'verify': verify}[a.cmd](a)


if __name__ == '__main__':
    sys.exit(main())
