#!/usr/bin/env python3
"""Capture private diagnostics and emit an explicit allowlist-only summary.

Private copies stay in <state>/provider-private. Only evidence/ is shareable,
and run.sh scans it against every retained credential before reporting.
"""
import datetime
import hashlib
import json
import os
import pathlib
import re
import subprocess
import sys
import tarfile

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
import harness  # noqa: E402  (site store view, provider custody)

s = pathlib.Path(sys.argv[1])
prefix = (s / 'prefix').read_text().strip()
ev = s / 'evidence'
os.environ['DOCKER_CONTEXT'] = os.environ.get('FLEET_MULTIPLANE_DOCKER_CONTEXT', 'colima-fleet-acceptance-tcg')
# The run parameters; the guest evidence below must show the accelerator.
ACCEL, RUNTIME, GROUP = harness.ACCEL, harness.RUNTIME, harness.GROUP
# The installer prints this with its receipt once it has partitioned the
# disk. A kernel message can still share the line, so it is found mid-line;
# the shell's trace of that printf shows the format, not a receipt.
PARTITIONED = re.compile(r'FLEET-PARTITIONED:([0-9a-f]{64})')
REDFISH = (s / 'site-provider').exists() and (s / 'site-provider').read_text().strip() == 'redfish'
SYNCED = (s / 'lab-dhcp').exists() and (s / 'lab-dhcp').read_text().strip() == 'synced'


def out(*args):
    return subprocess.check_output(args, text=True, timeout=60)


def fail(message):
    raise SystemExit(message + '; retain diagnostics and Unknown custody')


def kubectl(*args):
    return out('kubectl', '--kubeconfig', str(s / 'cell-admin.yaml'), '--request-timeout=30s', *args)


def kget(*args):
    return json.loads(kubectl(*args, '-o', 'json'))


def runtime(*command):
    return kubectl('-n', 'fleet-site', 'exec', 'deploy/fleet-site', '-c', 'libvirt', '--', *command)


def copy_out(source, destination, container='libvirt'):
    """Stream a directory of one site Pod container into private state
    through the cell API. The directories are the Pod's own scratch volumes:
    they hold what the Pod wrote since it last started."""
    destination.mkdir(mode=0o700, parents=True, exist_ok=True)
    p = subprocess.Popen(['kubectl', '--kubeconfig', str(s / 'cell-admin.yaml'), '-n', 'fleet-site', 'exec', 'deploy/fleet-site', '-c', container,
                          '--', 'tar', '-C', source, '-cf', '-', '.'], stdout=subprocess.PIPE)
    with tarfile.open(fileobj=p.stdout, mode='r|') as archive:
        archive.extractall(destination, filter='data')
    if p.wait(timeout=120):
        fail('could not copy ' + source + ' from the site Pod')


memory_events = dict(line.split() for line in runtime('cat', '/sys/fs/cgroup/memory.events').splitlines())
node_events = {node: dict(line.split() for line in out('docker', 'exec', prefix + '-' + node + '-control-plane', 'cat', '/sys/fs/cgroup/memory.events').splitlines())
               for node in ('cell', 'hub', 'platform')}
node_memory_events = node_events['cell']
if int(memory_events.get('oom_kill', '0')) or any(int(e.get('oom_kill', '0')) for e in node_events.values()):
    fail('site Pod or kind node OOM kill recorded; inspect memory.events')
for config, namespace in (('cell-admin.yaml', 'fleet-site'), ('cell-admin.yaml', 'flux-system'), ('host.yaml', 'flux-system'),
                          ('host.yaml', 'karmada-system'), ('platform-admin.yaml', 'flux-system'), ('platform-admin.yaml', 'milo-provider'),
                          ('platform-admin.yaml', 'milo-consumer-a'), ('platform-admin.yaml', 'milo-consumer-b')):
    for pod in json.loads(out('kubectl', '--kubeconfig', str(s / config), '--request-timeout=30s', '-n', namespace, 'get', 'pods', '-o', 'json'))['items']:
        for c in pod['status'].get('containerStatuses', []):
            if any(state.get('reason') == 'OOMKilled' for state in (c.get('lastState', {}).get('terminated') or {}, c.get('state', {}).get('terminated') or {})):
                fail('OOMKilled container in ' + namespace + '/' + pod['metadata']['name'])
routing = json.loads((s / 'routing.json').read_text())
if len(routing) != 2 or any(x['namespace'] != 'default' or x['watch'] != 'Added exact UID' for x in routing) or routing[0]['namespaceUID'] == routing[1]['namespaceUID'] or routing[0]['projectUID'] == routing[1]['projectUID']:
    fail('missing independent native project create/watch evidence')

custody_rules = json.loads((ev / 'custody-crd-rules.json').read_text())
if not custody_rules.get('objectsRemoved') or len(custody_rules.get('checks', [])) != 16 or not all(c.get('refused') for c in custody_rules['checks']):
    fail('the provider project API did not refuse every forbidden custody write')

phases = (s / 'phases.log').read_text()
REFLECTION_FAULTS = ('wrong-cell', 'foreign-observer', 'duplicate', 'wrong-assignment', 'wrong-device', 'wrong-operation', 'stale-fence', 'missing')
markers = ('custody-crd-rules: the provider project API refused every forbidden custody and operation write', 'Verified forbidden site/project/hub writes', 'allocate: verified', 'contention: consumer-a Bound', 'delivery: Karmada delivered exactly one',
           'complete: the site process completed the install', 'PXE succeeded cell-locally while hub/consumer disconnected; public Ready stayed False', 'install: verified',
           'delivery-faults: duplicate refused by the API', 'boot-denials: PASS', 'release: verified', 'release-status-a: consumer-a Machine Released', 'Installation Released, Ready False', 'reuse: verified', 'reuse-status: consumer-b Bound', 'release-b: verified', 'release-status-b: consumer-b Machine deleted',
           'import-inert: ', 'tenant-isolation: consumer B\'s project has no Device API', 'staff-access: staff read custody', 'contention-custody: custody holds the Device for the one MachineAllocation',
           'deadline-admit: the second installation was admitted', 'release-waits: the Machine is deleting', 'deadline-failed: the installation ended Failed at its deadline',
           'deadline-released: the release wipe was admitted',
           'wrong-location: denied before allocation', 'Flux restored the binding', 'flux-verify: 3 clusters Ready', 'cell Flux applied the dispatch revision',
           'Flux restored consumer-a', 'Flux on every cluster Ready at the current revision',
           'site-rbac: the site process reads and reports only its own handoffs', 'flux-final: platform, hub and cell Ready', 'one writer per site object') + tuple(m + ': management rejected' for m in REFLECTION_FAULTS)
# Markers only the release group prints. Every group prints the rest.
RELEASE_MARKERS = ('delivery-faults: duplicate refused by the API', 'boot-denials: PASS', 'release: verified', 'release-status-a: consumer-a Machine Released',
                   'Installation Released, Ready False', 'reuse: verified', 'reuse-status: consumer-b Bound', 'release-b: verified', 'release-status-b: consumer-b Machine deleted',
                   'deadline-admit: the second installation was admitted', 'release-waits: the Machine is deleting', 'deadline-failed: the installation ended Failed at its deadline',
                   'deadline-released: the release wipe was admitted',
                   'wrong-location: denied before allocation') + tuple(m + ': management rejected' for m in REFLECTION_FAULTS)
if not set(RELEASE_MARKERS) <= set(markers):
    fail('a group marker is not an acceptance marker')
skipped = RELEASE_MARKERS if GROUP == 'flux' else ()
# The synchronized DHCP check needs the release group's installations and wipes.
if SYNCED and GROUP != 'flux':
    markers += ('redfish-dhcp-synced: ',)
    markers += ('ipam: milo-os/ipam v0.6.0 aggregated by the provider Milo API', 'IPAM allocated every leased address')
    if not (s / 'evidence' / 'redfish-dhcp.json').exists():
        fail('synchronized lab DHCP left no redfish-dhcp.json evidence')
    if not (s / 'evidence' / 'ipam.json').exists():
        fail('synchronized lab DHCP left no ipam.json evidence')
    dhcp = json.loads((s / 'evidence' / 'redfish-dhcp.json').read_text())
    published = [o for o in dhcp['operations'] if o.get('published')]
    if not published or any(not o.get('ipam') or o['ipam']['claim'] != o['name'] + '-boot' or o['ipam']['allocationClaimRef'] != o['ipam']['claim']
                            or o['ipam']['allocatedCIDR'] != o['address'] + '/32' for o in published):
        fail('an operation booted without IPAM allocating its address to its own claim')
    if dhcp.get('claimsRemaining') != 0 or dhcp.get('allocationsRemaining') != 0:
        fail('IPAM still held boot address claims or allocations after the run')
# The Redfish suite's release group checks consumer A's release wipe when it
# ends, then runs a later cycle of the server for consumer B's new Machine,
# strands its release and recovers it.
RECOVERY_MARKERS = ('release-wiped: consumer-a', 'recycle-machine: consumer-b', 'reallocate-b: verified', 'install-b: verified',
                    'release-strand: consumer-b', 'release-recovery-stale: a recovery expecting fence', 'release-recovery: recovery ')
if REDFISH:
    markers += RECOVERY_MARKERS
    if GROUP == 'flux':
        skipped += RECOVERY_MARKERS
if REDFISH:
    markers += ('bmc-upstream: DMTF Redfish-Interface-Emulator 1.2.2 archive verified', 'bmc-self-test: upstream emulator and lab adapter self-test passed',
                'redfish-enroll: synthetic per-Device BMC credentials', 'redfish-baseline: both lab target disks present', 'redfish-discovery-faults: real emulator discovery',
                'a TLS key other than the pin reached no request', 'redfish-isolation: target B never started')
for marker in markers:
    if marker not in skipped and marker not in phases:
        fail('missing acceptance phase: ' + marker)

def site_operations():
    """The Device's journaled operations as the site process holds them,
    matched to the provider project's operations by site key: kind, name and
    fence. Expected order: consumer A's install, A's release wipe, consumer
    B's install, which failed at its deadline, and B's release wipe, with
    strictly increasing fences. In Redfish mode a later cycle follows: the
    install for consumer B's new Machine and the wipe of the staff recovery
    of its stranded release. A wipe the site refused before any step is not
    journaled. Each operation but the failed one Succeeded
    at its fence; that one is returned apart. The store is the site process's
    memory: it holds what ran since the site process started."""
    store, _ = harness.site_store(s)
    if store is None:
        fail('the site process did not answer for its store')
    journaled = harness.sanitized_operations(store, redfish=REDFISH)
    # Operations by site key; custody and allocations by kind and name.
    provider = {(i['kind'] + '/' + i['metadata']['name'] if i['kind'] in ('DeviceCustody', 'MachineAllocation') else harness.provider_key(i)): i for i in harness.custody(s)}
    failed_key = json.loads((s / 'deadline-install.json').read_text())['key']
    ops, failed = [], None
    if [o['fence'] for o in journaled] != sorted({o['fence'] for o in journaled}):
        fail('journaled fences are not strictly increasing: %s' % [o['fence'] for o in journaled])
    for o in journaled:
        p = provider.get(o['operation'])
        if o['operation'] == failed_key:
            st = (p or {}).get('status', {})
            if not p or p['kind'] != 'DeviceInstallation' or o['done'] or st.get('phase') != 'Failed' or st.get('reason') != 'DeadlineExceeded' or st.get('fence') != o['fence']:
                fail('the deadline installation did not end Failed at its fence: %s' % {k: st.get(k) for k in ('phase', 'reason', 'fence')})
            failed = dict(o, name=p['metadata']['name'], allocation=p['spec']['authority']['allocationRef']['name'], phase=st['phase'])
            continue
        if not p or p['kind'] != o['kind'] or not o['done']:
            fail('journaled operation %s is not a finished provider %s' % (o['operation'], o['kind']))
        st = p.get('status', {})
        if st.get('phase') != 'Succeeded' or st.get('fence') != o['fence']:
            fail('%s %s is %s at fence %s, journaled at fence %s' % (p['kind'], p['metadata']['name'], st.get('phase'), st.get('fence'), o['fence']))
        ops.append(dict(o, name=p['metadata']['name'], allocation=p['spec']['authority']['allocationRef']['name'], phase=st['phase'],
                        recovery=(p['spec'].get('recovery') or {}).get('name')))
    if failed is None:
        fail('the site journal holds no deadline installation')
    return store, ops, provider, failed


def lab_mac(system):
    """The boot NIC of a lab target, as the lab's VM definitions record it."""
    return next(t['mac'] for t in json.loads(pathlib.Path('hack/redfish-lab/targets.json').read_text()) if t['system'] == system).lower()


def check_sequence(ops, failed):
    """Consumer A's allocation holds the first install; the next is B's,
    whose installation failed at its deadline. Each wipe is its owner's
    first step, and both releases wiped the Device themselves. In Redfish
    mode the third allocation, for consumer B's new Machine, holds the later
    install, and the staff recovery of its stranded release wiped it."""
    a = ops[0]['allocation'] if ops else None
    b = next((o['allocation'] for o in ops if o['allocation'] != a), None)
    c = next((o['allocation'] for o in ops if o['allocation'] not in (a, b)), None) if REDFISH else None
    want = [('DeviceInstallation', a), ('DeviceWipe', a), ('DeviceWipe', b)] + ([('DeviceInstallation', c), ('DeviceWipe', c)] if REDFISH else [])
    if not a or not b or (REDFISH and not c) or failed['allocation'] != b or [(o['kind'], o['allocation']) for o in ops] != want:
        fail('expected %s, got %s' % (want, [(o['kind'], o['allocation']) for o in ops]))
    if any(o['kind'] == 'DeviceWipe' and o['name'] != (o['recovery'] or o['allocation']) + '-wipe-1' for o in ops):
        fail('a release or recovery wiped the Device other than with its first wipe step')
    if [bool(o['recovery']) for o in ops if o['kind'] == 'DeviceWipe'] != [False, False] + ([True] if REDFISH else []):
        fail('expected %s, got wipes %s' % ("A's and B's release wipes and the later cycle's recovery wipe" if REDFISH else 'two release wipes',
                                            [(o['name'], o['recovery']) for o in ops if o['kind'] == 'DeviceWipe']))
    return a, b, c


def custody_evidence(store, ops, provider, a, b, c=None):
    """Final provider custody: the Device returned to no holder, every
    allocation Released, and custody's fence no lower than the site's."""
    custody = next((i for i in provider.values() if i['kind'] == 'DeviceCustody' and i['metadata']['name'] == harness.DEVICE.split('/')[1]), None)
    allocations = {i['metadata']['name']: i for i in provider.values() if i['kind'] == 'MachineAllocation'}
    if not custody or a not in allocations or b not in allocations or (c and c not in allocations):
        fail('missing the Device custody or a consumer allocation in the provider project')
    spec = custody['spec']
    if spec.get('holder', {}).get('type') != 'None' or spec.get('activeOperation'):
        fail('final custody still has a holder or an operation: %s' % {k: spec.get(k) for k in ('holder', 'activeOperation')})
    # The last operation's fence is the last the site stored, and custody's
    # is no lower.
    if spec.get('fence', 0) < ops[-1]['fence'] or store.get('fence') != ops[-1]['fence']:
        fail('custody fence %s, site fence %s and the last operation fence %s disagree' % (spec.get('fence'), store.get('fence'), ops[-1]['fence']))
    record = {'observedAt': datetime.datetime.now(datetime.timezone.utc).isoformat(), 'device': harness.DEVICE,
              'custody': {'holder': spec['holder'], 'fence': spec['fence'], 'activeOperation': None},
              'siteFence': {'seen': store['fence']}, 'allocations': {}}
    for consumer, name in (('consumerA', a), ('consumerB', b)) + ((('consumerBLaterCycle', c),) if c else ()):
        m = allocations[name]
        if m.get('status', {}).get('phase') != 'Released' or m['spec']['deviceRef']['name'] != harness.DEVICE.split('/')[1]:
            fail('%s allocation %s is not Released for the Device' % (consumer, name))
        record['allocations'][consumer] = {'name': name, 'phase': 'Released', 'consumer': m['spec']['consumerRef'], 'machine': {k: m['spec']['machineRef'].get(k) for k in ('namespace', 'name')},
                                           'wipe': m['status'].get('wipe')}
    record['operations'] = [{k: o[k] for k in ('kind', 'name', 'operation', 'allocation', 'fence', 'phase')} for o in ops]
    (ev / 'custody.json').write_text(json.dumps(record, indent=2, sort_keys=True) + '\n')
    return record


def boot_record(store, collection, name):
    """One boot record of the Device, as the site process's store view
    returns it: every field but its boot token."""
    return ((store.get('records') or {}).get(collection) or {}).get(name) or {}


def libvirt_provider():
    raw = s / 'provider-private'
    raw.mkdir(mode=0o700, exist_ok=True)
    copy_out('/var/lib/fleet-local', raw)
    copy_out('/var/lib/fleet-boot', raw / 'boot-evidence', 'site')
    copy_out('/var/log/libvirt/qemu', raw / 'libvirt-qemu')
    store, ops, provider, failed = site_operations()
    a, b, _ = check_sequence(ops, failed)
    installs = [o for o in ops if o['kind'] == 'DeviceInstallation']
    wipes = [o for o in ops if o['kind'] == 'DeviceWipe']

    receipts, starts = [], {}
    for o in installs:
        uid = o['operation']
        directory = raw / 'vm' / harness.key(harness.DEVICE) / harness.key(uid)
        boot = boot_record(store, 'vmboot', harness.key(uid))
        if not boot.get('closed') or boot.get('open') or boot.get('fence') != o['fence']:
            fail('boot admission not closed at the install fence')
        if boot.get('accelerator') != ACCEL:
            fail('the journal bound accelerator %s, not %s' % (boot.get('accelerator'), ACCEL))
        log = raw / 'boot-evidence' / harness.key(uid) / 'boot-delivery.log'
        written = log.read_text() if log.exists() else ''
        for name in ('boot.ipxe', 'kernel', 'installer.gz'):
            if not any('write-complete ' + name + ' bytes=' in line for line in written.splitlines()):
                fail('missing completed broker write for ' + name)
        for filename, marker in (('installer.log', 'FLEET-INSTALLED:'), ('disk.log', 'FLEET-DISK-BOOT:')):
            p = directory / filename
            lines = [line.strip() for line in p.read_text(errors='replace').splitlines()] if p.exists() else []
            if lines.count(marker + boot['receipt']) != 1 or sum(1 for l in lines if l.startswith(marker)) != 1:
                fail('expected exactly one exact guest receipt in ' + filename)
            receipts.append({'operation': uid, 'fence': o['fence'], 'path': str(p.relative_to(raw)), 'marker': marker.rstrip(':'), 'sha256': hashlib.sha256(p.read_bytes()).hexdigest()})
        partitions = PARTITIONED.findall((directory / 'installer.log').read_text(errors='replace'))
        if partitions != [boot['receipt']]:
            fail('installer partitioned the disk %d times, not exactly once for this operation' % len(partitions))
        installer, disk = (directory / 'installer.xml').read_text(), (directory / 'disk.xml').read_text()
        if "boot dev='network'" not in installer or '<kernel>' in installer or '<initrd>' in installer:
            fail('installer domain is not firmware network boot only')
        if '<interface' in disk or '<kernel>' in disk or '<initrd>' in disk or "boot dev='hd'" not in disk:
            fail('disk-only boot has a NIC or direct kernel')
        if '52:54:00:77:00:02' not in (directory / 'dhcp-leases.txt').read_text():
            fail('missing DHCP lease for the installer NIC')
        # libvirt appends one 'starting up' block per QEMU start. Independent of the
        # journal, this proves one firmware-network installer start and one disk start.
        qemu = (raw / 'libvirt-qemu' / (harness.domain_name(uid) + '.log')).read_text(errors='replace')
        blocks = harness.start_blocks(qemu)
        network = [b for b in blocks if '-netdev' in b and '52:54:00:77:00:02' in b]
        disk_only = [b for b in blocks if '-netdev' not in b and 'virtio-disk0' in b]
        # Every component ran the selected accelerator: both domain definitions
        # and every QEMU command line libvirt logged.
        domain_types = {re.match(r"<domain type='(\w+)'", x).group(1) for x in (installer, disk)}
        qemu_accels = [re.findall(r'-accel (\w+)', b) for b in blocks]
        if domain_types != {'kvm' if ACCEL == 'kvm' else 'qemu'} or any(a != [ACCEL] for a in qemu_accels):
            fail('guest accelerator is not %s: domain types %s, QEMU accelerators %s' % (ACCEL, sorted(domain_types), qemu_accels))
        starts[uid] = {'qemuStarts': len(blocks), 'networkInstallerStarts': len(network), 'diskOnlyStarts': len(disk_only), 'accelerator': ACCEL}
        if len(blocks) != 2 or len(network) != 1 or len(disk_only) != 1 or blocks.index(network[0]) != 0:
            fail('expected exactly one network installer start followed by one disk-only start, got %s' % starts[uid])
    # The release wipes deleted every installation disk of the Device.
    if list((raw / 'vm').rglob('disk.raw')):
        fail('a wiped Device still has an installation disk')
    domains = runtime('virsh', '--connect', 'qemu:///system?socket=/run/fleet-libvirt/libvirt-sock', 'list', '--all', '--name').strip()
    if domains:
        fail('provider domain remains after the wipes')
    denials = (s / 'boot-denials.txt').read_text().strip() if (s / 'boot-denials.txt').exists() else ''
    if not denials.startswith('PASS'):
        fail('missing live closed-boot HTTP denial evidence')
    custody = custody_evidence(store, ops, provider, a, b)
    return ops, installs, wipes, custody, receipts, starts, denials


def redfish_provider():
    """Redfish mode: lab target A carries every operation.
    Independent of the journal, its serial console proves one exact receipt
    per boot, libvirt's QEMU log proves the boot order and count, the BMC
    audit proves one On per boot, and target B never ran."""
    raw.mkdir(mode=0o700, exist_ok=True)
    copy_out('/var/lib/fleet-boot', raw / 'boot-evidence', 'site')
    copy_out('/var/log/libvirt/qemu', raw / 'libvirt-qemu')
    copy_out('/var/lib/fleet-lab-console', raw / 'lab-console')
    store, ops, provider, failed = site_operations()
    a_alloc, b_alloc, c_alloc = check_sequence(ops, failed)
    installs = [o for o in ops if o['kind'] == 'DeviceInstallation']
    wipes = [o for o in ops if o['kind'] == 'DeviceWipe']
    enrollment = json.loads(next(l for l in pathlib.Path('config/site/redfish/services/enrollment.yaml').read_text().splitlines() if l.strip().startswith("enrollment: '{")).split("'")[1])
    a = next(t for t in enrollment['targets'] if t['device'] == harness.DEVICE)
    if a['systemID'] != 'System-1' or a['console'] != 'target-a.log':
        fail('the allocated Device is not enrolled as lab target A')
    console = [l.strip() for l in (raw / 'lab-console' / 'target-a.log').read_text(errors='replace').splitlines()]
    expected, receipts = [], []
    for o in ops:
        boot = boot_record(store, 'boot', o['operation'])
        if not boot.get('closed') or boot.get('phase') or boot.get('fence') != o['fence'] or boot.get('mac') != lab_mac(a['systemID']):
            fail('an operation did not keep a closed boot admission for target A at its fence')
        want = ['FLEET-INSTALLED:' + boot['receipt'], 'FLEET-DISK-BOOT:' + boot['receipt']] if o['kind'] == 'DeviceInstallation' else ['FLEET-WIPED:%s:%d' % (boot['receipt'], a['diskBytes'])]
        for line in want:
            if console.count(line) != 1:
                fail('expected exactly one exact console receipt %s for %s' % (line.split(':')[0], o['kind']))
            expected.append(console.index(line))
        receipts.append({'operation': o['operation'], 'kind': o['kind'], 'fence': o['fence'],
                         'receipts': [line.split(':')[0] for line in want], 'receiptSHA256': hashlib.sha256(boot['receipt'].encode()).hexdigest()})
        log = raw / 'boot-evidence' / harness.key(o['operation']) / 'boot-delivery.log'
        written = log.read_text() if log.exists() else ''
        for name in ('boot.ipxe', 'kernel', 'installer.gz'):
            if 'write-complete ' + name + ' bytes=' not in written:
                fail('missing completed boot delivery of %s for %s' % (name, o['kind']))
    # The commissioning's one burn-in receipt came before every operation's.
    burnin = [i for i, l in enumerate(console) if l.startswith('FLEET-BURNIN:')]
    if len(burnin) != 1 or not console[burnin[0]].endswith(':passed') or (expected and burnin[0] > min(expected)):
        fail('expected exactly one passed burn-in receipt before the first operation receipt')
    if expected != sorted(expected) or sum(1 for l in console if l.startswith(('FLEET-INSTALLED:', 'FLEET-DISK-BOOT:', 'FLEET-WIPED:'))) != len(expected):
        fail('console receipts are out of order or include another operation')
    installed = [boot_record(store, 'boot', o['operation'])['receipt'] for o in ops if o['kind'] == 'DeviceInstallation']
    partitions = [r for l in console for r in PARTITIONED.findall(l)]
    if len(installed) != 2 or partitions != installed:
        fail('the installer partitioned the target disk %d times, not once for each of the two finished installs' % len(partitions))
    qemu = (raw / 'libvirt-qemu' / 'fleet-lab-target-a.log').read_text(errors='replace')
    blocks = harness.start_blocks(qemu)
    order = harness.boot_kinds(qemu)
    starts = {'targetA': order, 'targetB': (raw / 'libvirt-qemu' / 'fleet-lab-target-b.log').read_text(errors='replace').count(': starting up ')
              if (raw / 'libvirt-qemu' / 'fleet-lab-target-b.log').exists() else 0}
    # The commissioning's burn-in, A install (network, disk), A wipe, B's
    # install (its network boot was withheld by the lab boot hook), B wipe,
    # the later cycle's install (network, disk) and its recovery wipe. The
    # stranded release's refused wipes started nothing.
    if order != ['network', 'network', 'disk', 'network', 'network', 'network', 'network', 'disk', 'network'] or starts['targetB']:
        fail('expected target A boots network (burn-in), network, disk, network, network, network, network, disk, network and no target B start; got %s; '
             "target A's devices with a boot index, by start: %s" % (starts, harness.boot_devices(qemu)))
    # Every lab target start ran the selected accelerator: libvirt logs each
    # QEMU command line, which names the accelerator it ran. The adapter
    # defines a target only while the site runtime publishes the same one.
    qemu_accels = [re.findall(r'-accel (\w+)', b) for b in blocks]
    if any(x != [ACCEL] for x in qemu_accels):
        fail('lab target accelerator is not %s: QEMU accelerators %s' % (ACCEL, qemu_accels))
    starts['accelerator'] = ACCEL
    audit = [json.loads(l) for l in (ev / 'redfish-audit.jsonl').read_text().splitlines()]
    # The commission phase's effects were checked at its mark; these are the
    # operations' after it.
    commission = json.loads((s / 'redfish' / 'commission.json').read_text())
    if commission['onRequestsToTargetA'] != 1:
        fail('the commissioning did not boot target A exactly once')
    if any('/System-1' not in e['path'] for e in audit if e['method'] not in ('GET', 'HEAD')):
        fail('a target other than System-1 received an effect')
    effects = [e for e in audit[commission['auditEntries']:] if e['method'] not in ('GET', 'HEAD')]
    ons = [e for e in effects if e.get('resetType') == 'On']
    # One per target A start after the commissioning: A's install (network,
    # disk), A's wipe, B's install and wipe, the later install (network,
    # disk) and its recovery wipe.
    if len(ons) != 8 or any(not e.get('effect', '').startswith('started') for e in ons) or any('/System-1' not in e['path'] for e in effects):
        fail('expected exactly eight effective On requests, all to System-1, and no other target effect')
    # Each boot was requested once: one journaled power-on step per phase.
    powered = sum(1 for o in ops + [failed] for n, st in o['steps'] if n.endswith('-power-on') and st == 'Done')
    if powered != len(ons):
        fail('journaled %d power-on steps for %d effective On requests' % (powered, len(ons)))
    if runtime('virsh', '--connect', 'qemu:///system?socket=/run/fleet-libvirt/libvirt-sock', 'list', '--name').strip():
        fail('a lab target is still running')
    for name in ('redfish-upstream.json', 'redfish-enrollment.json', 'redfish-discovery-faults.json', 'redfish-isolation.json'):
        if not (ev / name).exists():
            fail('missing Redfish evidence ' + name)
    denials = (s / 'boot-denials.txt').read_text().strip() if (s / 'boot-denials.txt').exists() else ''
    if not denials.startswith('PASS'):
        fail('missing live closed-boot HTTP denial evidence')
    starts['redfishEffects'] = [{k: e.get(k) for k in ('method', 'path', 'status', 'resetType', 'boot', 'effect', 'fault')} for e in effects]
    custody = custody_evidence(store, ops, provider, a_alloc, b_alloc, c_alloc)
    return ops, installs, wipes, custody, receipts, starts, denials


flux_files = ('flux-verify.json', 'flux-initial.json', 'flux-rbac-restore.json', 'flux-final.json', 'flux-ownership-final.json', 'site-rbac.json')


def flux_evidence():
    for name in flux_files:
        if not (ev / name).exists():
            fail('missing Flux evidence ' + name)
    flux_revisions = json.loads((s / 'flux-revisions.json').read_text())
    final = json.loads((ev / 'flux-final.json').read_text())
    for cluster, snap in final.items():
        if snap['sources']['flux-system/fleet-gitops']['artifactRevision'] != flux_revisions[-1]['fluxRevision']:
            fail('%s did not end on the final source revision' % cluster)
        if any(k['lastAppliedRevision'] != flux_revisions[-1]['fluxRevision'] or k['suspend'] for n, k in snap['kustomizations'].items()):
            fail('%s has a Kustomization not at the final revision' % cluster)
    return flux_revisions


if GROUP == 'flux':
    # The Flux group stops after the core install and the Flux scenarios: the
    # Device stays allocated to consumer A, so the release, wipe and custody
    # checks belong to the release group, which runs the same core install.
    flux_revisions = flux_evidence()
    failure_scenarios = {name: json.loads((ev / (name + '.json')).read_text()) for name in ('import-inert', 'staff-access', 'contention')}
    summary = {'schemaVersion': 3, 'acceptance': 'evidence-verified', 'suite': 'acceptance', 'group': GROUP,
               'observedAt': datetime.datetime.now(datetime.timezone.utc).isoformat(), 'prefix': prefix,
               'qualification': {'kvm': ACCEL == 'kvm', 'productionAuthority': False, 'productionEquivalence': False},
               'scenarios': {'gitops': {'sourceRevisions': [{k: r[k] for k in ('revision', 'digest', 'purpose', 'gitHead', 'contentSumsSHA256', 'files')} for r in flux_revisions],
                                        'evidence': list(flux_files)},
                             'failureScenarios': failure_scenarios, 'custodyCRDRules': custody_rules},
               'runtimePodMemoryEvents': {key: int(value) for key, value in memory_events.items()},
               'nodeMemoryEvents': {node: {key: int(value) for key, value in e.items()} for node, e in node_events.items()}}
    (ev / 'summary.json').write_text(json.dumps(summary, indent=2) + '\n')
    print('evidence: sanitized summary ' + str(ev / 'summary.json') + ' (flux group)')
    sys.exit(0)

raw = s / 'provider-private'
ops, installs, wipes, custody, receipts, starts, denials = (redfish_provider if REDFISH else libvirt_provider)()

# Cell execution: the one site Pod that ran every operation, and what it
# published on each delivered handoff.
delivered = kget('-n', 'fleet-coordination', 'get', 'machineallocationhandoffs', '-l', 'coordination.fleet.datumapis.com/role=assignment')['items']
handoffs = {h['metadata']['name']: json.loads(h['spec']['assignmentJSON']) for h in delivered}
deployments = {d['metadata']['name']: {'uid': d['metadata']['uid'], 'availableReplicas': d['status'].get('availableReplicas', 0),
                                       'fluxLayer': d['metadata'].get('labels', {}).get('kustomize.toolkit.fluxcd.io/name'),
                                       'containers': [c['name'] for c in d['spec']['template']['spec']['containers']],
                                       'volumes': {v['name']: next(k for k in v if k != 'name') for v in d['spec']['template']['spec'].get('volumes', [])}}
               for d in kget('-n', 'fleet-site', 'get', 'deployments')['items']}
site_pods = [{'uid': p['metadata']['uid'], 'startedAt': p['status'].get('startTime'),
              'restarts': {c['name']: c.get('restartCount', 0) for c in p['status'].get('containerStatuses', [])}}
             for p in kget('-n', 'fleet-site', 'get', 'pods', '-l', 'app.kubernetes.io/name=fleet-site')['items'] if not p['metadata'].get('deletionTimestamp')]
claims = kget('-n', 'fleet-site', 'get', 'persistentvolumeclaims')['items']
site = deployments.get('fleet-site', {})
if sorted(deployments) != ['fleet-site'] or site['availableReplicas'] != 1 or site['fluxLayer'] != 'fleet-site-services':
    fail('the site is not the one Flux-owned fleet-site Deployment: %s' % sorted(deployments))
if claims or any(kind not in ('emptyDir', 'configMap', 'secret', 'projected') for kind in site['volumes'].values()):
    fail('the site Pod uses a volume that outlives it: %s, claims %s' % (site['volumes'], [c['metadata']['name'] for c in claims]))
# The store is the site process's memory, so a restart of the site container
# would have emptied it mid-run.
if len(site_pods) != 1 or site_pods[0]['restarts'].get('site'):
    fail('the site process restarted during the run: %s' % site_pods)
execution = {
    'observedAt': datetime.datetime.now(datetime.timezone.utc).isoformat(),
    'siteDeployments': deployments,
    'sitePod': site_pods[0],
    'persistentVolumeClaims': 0,
    'ownership': 'Flux Kustomization fleet-site-services owns the site Deployment and the boot Service; the site process runs each delivered operation itself',
    'store': 'the site process holds fences, journal, records and results in memory; a restarted site starts empty',
    'published': [{'handoff': h['metadata']['name'], 'kind': handoffs[h['metadata']['name']]['operation']['kind'], 'name': handoffs[h['metadata']['name']]['operation']['name'],
                   'fence': handoffs[h['metadata']['name']]['fence'], 'resultPhase': (((h.get('status') or {}).get('observation') or {}).get('result') or {}).get('phase')} for h in delivered],
    'install': json.loads((ev / 'install.json').read_text()),
    'deliveryFaults': json.loads((ev / 'delivery-faults.json').read_text()),
    'authority': 'a published result and Flux Ready are execution facts only; the custody coordinator accepted only Karmada-reflected results the site stored at each fence',
}
(ev / 'kubernetes-execution.json').write_text(json.dumps(execution, indent=2, sort_keys=True) + '\n')
arch = out('docker', 'info', '--format', '{{.Architecture}}').strip()
flux_revisions = flux_evidence()
write_env = json.loads((s / 'gitops-environment.json').read_text())
# The #174 failure scenarios, each written by hack/multiplane/scenarios.py.
FAILURE_SCENARIOS = ('import-inert', 'staff-access', 'contention', 'release-waits', 'deadline-failed', 'deadline-released')
failure_scenarios = {}
for name in FAILURE_SCENARIOS:
    if not (ev / (name + '.json')).exists():
        fail('missing failure scenario evidence ' + name)
    failure_scenarios[name] = json.loads((ev / (name + '.json')).read_text())

summary = {
    # The evidence verified; the run is not finished. Only result.json, which
    # run.sh writes last, records whether the run passed.
    'schemaVersion': 3, 'acceptance': 'evidence-verified', 'resumed': (s / 'resume.json').exists(), 'suite': 'acceptance', 'group': GROUP,
    'observedAt': datetime.datetime.now(datetime.timezone.utc).isoformat(), 'prefix': prefix,
    'qualification': {'nativeMiloProjectAPIs': True, 'actualKarmadaDeliveryAndReflection': True, 'realLocalPXE': True,
                      'siteProcessExecution': True, 'persistentVolumes': False, 'fluxReconciledServices': True,
                      'kvm': ACCEL == 'kvm', 'uefi': False, 'productionAuthority': False, 'productionEquivalence': False},
    'versions': {'milo': 'v0.32.5', 'karmada': 'v1.16.0', 'flux': 'v2.9.6', 'kindNode': 'v1.35.0', 'architecture': arch, 'guestArchitecture': 'amd64', 'accelerator': ACCEL, 'firmware': 'SeaBIOS/iPXE (legacy BIOS)'},
    'scenarios': {
        'exclusiveContention': True,
        'partitionPublicReadyStayedFalse': True,
        'kubernetesExecution': 'kubernetes-execution.json',
        'gitops': {'sourceRevisions': [{k: r[k] for k in ('revision', 'digest', 'purpose', 'gitHead', 'contentSumsSHA256', 'files')} for r in flux_revisions],
                   'evidence': list(flux_files), 'siteImage': write_env['siteImage'],
                   'behaviorScenarios': 'not run; the Flux qualification suite runs them'},
        'installerStarts': starts,
        'reflectionRejections': list(REFLECTION_FAULTS),
        'failureScenarios': failure_scenarios,
        'wrongLocationDeniedBeforeAllocation': json.loads((ev / 'wrong-location.json').read_text()),
        'custodyCRDRules': custody_rules,
        'releasedProjection': {'consumerA': {'machine': 'Released, Bound False, Ready False, no currentInstallationRef, no Fleet finalizer', 'installation': 'Released, Ready False'},
                               'consumerB': {'machine': 'Released, Bound False, Ready False, no currentInstallationRef, no Fleet finalizer'}},
        'wipeAndReuse': {'fences': [o['fence'] for o in ops], 'wipes': [o['name'] for o in wipes], 'domainsAfterWipe': [], 'disksAfterWipe': 0},
        'custody': 'custody.json',
        'closedBootDenials': denials,
    },
    'operations': [{'operation': o['operation'], 'kind': o['kind'], 'name': o['name'], 'allocation': o['allocation'], 'fence': o['fence'], 'phase': o['phase'],
                    'inputDigest': next((h['inputDigest'] for h in handoffs.values() if harness.operation_key(h['operation']['kind'], h['operation']['name'], h['fence']) == o['operation']), None)} for o in ops],
    'projectRouting': routing, 'brokerWriteCompletion': True, 'guestEvidence': receipts,
    'runtimePodMemoryEvents': {key: int(value) for key, value in memory_events.items()},
    'cellNodeMemoryEvents': {key: int(value) for key, value in node_memory_events.items()},
    'nodeMemoryEvents': {node: {key: int(value) for key, value in e.items()} for node, e in node_events.items()},
    'seams': ['static-token root RBAC', 'independent local Milo roots on one platform kind cluster (Flux-managed workloads, bootstrap-enrolled credentials, fixture project bootstrap)',
              'plain-HTTP unsigned local OCI registry as the Flux source', 'bootstrap-minted 24h ServiceAccount tokens and member Secret', 'synthetic source-use admission and publication',
              'synthetic quota and settlement', 'synthetic hardware enrollment mapping', 'networkless workload',
              'privileged disposable VM runtime container in the site Pod on a single kind node',
              'trusted services authors: the site process reaches root libvirtd through its socket',
              'no failure recovery: a restarted site starts from an empty store, and the run fails if the site process restarts',
              'reflection faults injected with bootstrap credentials while the Karmada controller is stopped'],
    'privateArtifacts': 'state directory outside evidence/ contains authority; do not publish',
}
if RUNTIME == 'ci':
    # A GitHub-hosted runner is a cloud VM: KVM there is nested virtualization,
    # a qualification target separate from the Colima TCG runs and from hardware.
    summary['qualification'].update(runtime='GitHub-hosted runner (CI mode)', physicalHardware=False)
if REDFISH:
    summary['qualification'].update(redfishExecutor=True, dmtfRedfishInterfaceEmulator='1.2.2 (unmodified) + lab-only libvirt adapter', bootedWipeEnvironment=True,
                                    physicalHardware=False, physicalBMC=False, vendorRedfishQualified=False, bmcTLS=True, mediaSanitization=False)
    summary['scenarios']['wipeAndReuse'] = {'fences': [o['fence'] for o in ops], 'installs': len(installs), 'wipes': [o['name'] for o in wipes], 'reinstallOnReusedTarget': True,
                                            'wipe': 'PXE-booted wipe environment zeroed and read back the whole 2 GiB virtual disk; the harness hashed the disk file as all zeroes. Logical test wipe, not media sanitization.'}
    if not (ev / 'release-wiped.json').exists():
        fail('missing release cleanup evidence release-wiped.json')
    summary['scenarios']['releaseCleanup'] = json.loads((ev / 'release-wiped.json').read_text())
    summary['scenarios']['releasedProjection']['consumerBLaterCycle'] = {'machine': 'Released by the release-recovered phase after the staff recovery'}
    recovery_files = ('release-strand.json', 'release-recovery-stale.json', 'release-recovery.json')
    for name in recovery_files:
        if not (ev / name).exists():
            fail('missing release recovery evidence ' + name)
    summary['scenarios']['releaseRecovery'] = {name[:-len('.json')]: json.loads((ev / name).read_text()) for name in recovery_files}
    summary['scenarios']['redfish'] = {'evidence': ['redfish-upstream.json', 'redfish-enrollment.json', 'redfish-discovery-faults.json',
                                                    'redfish-isolation.json', 'redfish-audit.jsonl'],
                                       'bootOrderTargetA': starts['targetA'], 'targetBStarts': starts['targetB'], 'effects': starts['redfishEffects']}
    summary['seams'] = [x for x in summary['seams'] if 'root libvirtd' not in x] + [
        'DMTF Redfish Interface Emulator with a lab-only adapter in place of a physical BMC; libvirt/QEMU TCG VMs in place of servers',
        'Basic authentication over TLS pinned to a lab key generated per run, with synthetic per-Device credential Secrets enrolled by the harness (no rotation or vault)',
        ('synchronized lab DHCP: Kea in the site Pod fed by the site reservation feed, boot addresses from IPAM (milo-os/ipam v0.6.0, its own PostgreSQL, quota off) '
         'aggregated by the provider Milo API with a bootstrap-marked Available APIService, no relay or switch'
         if SYNCED else 'static lab provisioning network (libvirt dnsmasq)') + ' with MAC-chained iPXE; MAC is routing, not authentication',
        'installation receipts read from a read-only serial-console capture (stand-in for SOL or an installer callback)',
        'trusted services authors: the site process reads each BMC credential Secret by name; only the runtime and the lab BMC hold the libvirt socket',
        'one allocatable lab target; the site store fences each Device separately']
    if SYNCED:
        service = json.loads((ev / 'ipam.json').read_text())
        summary['scenarios']['bootAddresses'] = {'evidence': ['ipam.json', 'redfish-dhcp.json'], 'ipam': service['service'], 'image': service['image'], 'imageID': service['imageID'],
                                                 'storage': service['storage'], 'quota': service['quota'], 'pool': service['pool']['spec']['cidr'],
                                                 'operations': [{k: o[k] for k in ('kind', 'name', 'address')} | {'allocation': o['ipam']['allocation']} for o in published],
                                                 'claimsRemaining': 0, 'allocationsRemaining': 0, 'poolCapacityAfter': dhcp['poolCapacityAfter']}
(ev / 'summary.json').write_text(json.dumps(summary, indent=2) + '\n')
for name in ('source-SHA256SUMS', 'sysctl.json'):
    if (s / name).exists():
        (ev / name).write_text((s / name).read_text())
paths = [s / 'site-bin' / 'fleet-multiplane', s / 'fleet-multiplane-host']
(ev / 'binary-SHA256SUMS').write_text(''.join(hashlib.sha256(p.read_bytes()).hexdigest() + '  ' + p.name + '\n' for p in paths))
(ev / 'image-id').write_text(out('docker', 'image', 'inspect', prefix + '-site-image', '--format', '{{.Id}}').strip() + '\nregistry digest ' + write_env['siteImageDigest'] + '\n' + (
    'bmc image ' + out('docker', 'image', 'inspect', prefix + '-bmc-image', '--format', '{{.Id}}').strip() + '\nbmc registry digest ' + write_env['bmcImageDigest'] + '\n' if REDFISH else ''))
print('evidence: sanitized summary ' + str(ev / 'summary.json'))
