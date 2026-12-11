#!/usr/bin/env python3
"""Offline tests for media_steps.py with a fake kubectl; never contacts a cluster."""
import json
import os
import pathlib
import re
import subprocess
import sys
import tempfile

root = pathlib.Path(sys.argv[1])
sys.path[:0] = [str(root / 'hack/multiplane'), str(root / 'hack/redfish-lab')]
import fleet_lab_adapter as adapter  # noqa: E402
import harness  # noqa: E402

failures = []


def check(name, ok, detail=''):
    if not ok:
        failures.append(name + (': ' + detail if detail else ''))


# Answers the reads of the evidence phase from FAKE_WORLD, and refuses
# everything else.
FAKE = r'''#!PYTHON
import json, os, sys
a = sys.argv[1:]
world = json.load(open(os.environ['FAKE_WORLD']))
command = ' '.join(a[a.index('--') + 1:] if '--' in a else a[a.index('get'):])
if command not in world: sys.exit(1)
print(world[command])
'''.replace('#!PYTHON', '#!' + sys.executable)

TARGET = next(t for t in json.loads((root / 'hack/redfish-lab/targets.json').read_text()) if t['system'] == 'System-1')
# What libvirt attaches to a lab target with both media inserted. It knows no
# disk: the lab attaches its disk with QEMU arguments of its own. The test
# takes the NIC model of libvirt's XML as the driver QEMU logs. They are the
# same name for e1000. Another model may log another driver, such as
# virtio-net-pci for virtio: then name the QEMU driver here.
NIC = re.search(r"<model type='(\w+)'/>", adapter.domain_xml(TARGET, 'network'))[1]
ATTACHED = {'network': {'driver': NIC, 'netdev': 'hostnet0', 'id': 'net0', 'mac': TARGET['mac']},
            'cdrom': {'driver': 'ide-cd', 'bus': 'ide.1', 'unit': 0, 'id': 'ide0-1-0'},
            'cdrom2': {'driver': 'ide-cd', 'bus': 'ide.1', 'unit': 1, 'id': 'ide0-1-1'}}
# The CD drives name the driver that libvirt gives the lab's bus='ide' media:
# the test fixes it. A drive that no lab target has:
USB = {'driver': 'usb-storage', 'bus': 'usb.0', 'id': 'usb-disk0'}


def attached_devices(boot):
    """The devices libvirt attaches for one start. It gives boot index 1 to the
    device it boots from; the disk keeps the index the lab gives it."""
    attached = dict(ATTACHED, usb=USB) if boot == 'usb' else ATTACHED
    return [dict(d, bootindex=1) if name == boot else d for name, d in attached.items()]


def lab_arguments(boot):
    """The QEMU arguments of the lab itself, as pairs of flag and value."""
    lab = re.findall(r"<qemu:arg value='([^']*)'/>", adapter.domain_xml(TARGET, boot))
    return [' '.join(pair) for pair in zip(lab[::2], lab[1::2])]


def start_text(*arguments):
    """One start in libvirt's QEMU log, with these QEMU arguments."""
    return '2026-01-01 00:00:00.000+0000: starting up libvirt version: 9.0.0\n' + ' \\\n'.join(['/usr/bin/qemu-system-x86_64', *arguments]) + '\n'


def qemu_start(boot):
    """One start in libvirt's QEMU log."""
    return start_text('-boot strict=on', *["-device '%s'" % json.dumps(d, separators=(',', ':')) for d in attached_devices(boot)], *lab_arguments(boot))


def write_fake_kubectl(tmp):
    """Put the fake kubectl in tmp/bin and return that directory."""
    (tmp / 'bin').mkdir()
    kubectl = tmp / 'bin' / 'kubectl'
    kubectl.write_text(FAKE)
    kubectl.chmod(0o755)
    return kubectl.parent


def write_state(state):
    """Write the state of a suite that passed every earlier phase."""
    for d in ('evidence', 'site-bin', 'media-central/windows'):
        (state / d).mkdir(parents=True)
    for name in ('prefix', 'site-bin/fleet-multiplane', 'fleet-multiplane-host'):
        (state / name).write_text('')
    for name in ('evidence/media-offer', 'media-failed-report', 'media-failed-download', 'media-failed-eject', 'media-stray-address', 'media-release', 'media-stale'):
        (state / (name + '.json')).write_text('{}')
    (state / 'redfish-baseline.json').write_text(json.dumps({'targetB': {'diskSHA256': '0' * 64}}))


def four_installs(state):
    """Write the four installs to state and return the cluster's answers about them."""
    # The first install's report was refused; the second's named a download.
    digests = {'image': 'sha256:' + '1' * 64, 'bootstrap': 'sha256:' + '2' * 64}
    reports = [None, dict(digests, downloads=[{'name': 'extension'}]), digests, digests]
    installs, media = [], {}
    for fence, report in enumerate(reports, 1):
        op = {'kind': 'DeviceInstallation', 'metadata': {'name': 'install-%d' % fence}, 'spec': {'delivery': {'method': 'VirtualMedia'}},
              'status': {'fence': fence, 'phase': 'Succeeded' if fence == len(reports) else 'Failed'}}
        key = harness.operation_key(op['kind'], op['metadata']['name'], fence)
        installs.append(op)
        media[key] = digests
        (state / 'media-central/windows' / (harness.key(key) + '.json')).write_text(json.dumps({'tokenSHA256': '3' * 64, 'report': report}))
    return {'get deviceinstallations -o json': json.dumps({'items': installs}),
            'fleet-multiplane store --device ' + harness.DEVICE: json.dumps({'records': {'media': media}})}


def evidence(boots):
    """Run the evidence phase on a suite that passed every earlier phase, with
    target A started from each of boots in turn."""
    with tempfile.TemporaryDirectory() as tmp:
        tmp = pathlib.Path(tmp)
        bindir = write_fake_kubectl(tmp)
        state = tmp / 'state'
        write_state(state)
        world = four_installs(state)
        world['cat /var/log/libvirt/qemu/fleet-lab-target-a.log'] = ''.join(qemu_start(b) for b in boots)
        world['sha256sum /var/lib/fleet-lab/disks/target-b.raw'] = '0' * 64 + '  target-b.raw'
        (tmp / 'world.json').write_text(json.dumps(world))
        env = dict(os.environ, PATH='%s:%s' % (bindir, os.environ['PATH']), FAKE_WORLD=str(tmp / 'world.json'))
        r = subprocess.run([sys.executable, str(root / 'hack/multiplane/media_steps.py'), 'evidence', str(state)], text=True, capture_output=True, env=env, timeout=60)
        return r, read_record(state / 'evidence' / 'virtual-media.json')


def read_record(path):
    return json.loads(path.read_text()) if path.exists() else None


# The kind of each start, read from the log.
for name, boot, want in (('the network', 'network', 'network'), ('media', 'cdrom', 'cdrom'), ('the NVMe disk', 'hd', 'disk'),
                         ('a USB drive, which the lab does not have', 'usb', 'unknown')):
    got = harness.boot_kinds(qemu_start(boot))
    check('a start from %s reads as %s' % (name, want), got == [want], 'got %s' % got)
no_index = start_text("-device '%s'" % json.dumps(ATTACHED['cdrom']))
check('a start with no boot index reads as unknown', harness.boot_kinds(no_index) == ['unknown'])
# The lowest boot index is a number: 10 comes after 2.
tenth = start_text("-device nvme,drive=lab-disk,bootindex=10", """-device '{"driver":"e1000","bootindex":2}'""")
check('the lowest boot index is read as a number', harness.boot_kinds(tenth) == ['network'])
# libvirt's floppy drive names its boot index in a form the reader does not
# read. The lab's disk must not decide such a start, and the failure message
# must say why it is unknown.
floppy = start_text("""-device '{"driver":"isa-fdc","driveA":"libvirt-3-format","bootindexA":1}'""", *lab_arguments('hd'))
kinds, devices = harness.boot_kinds(floppy), harness.boot_devices(floppy)
check('a start with a boot index the reader cannot read is unknown', kinds == ['unknown'], 'got %s' % kinds)
check('the devices of such a start count the boot index the reader cannot read', devices == ['nvme=2 unread=1'], 'got %s' % devices)
check('a log with two starts reads each', harness.boot_kinds(qemu_start('network') + qemu_start('hd')) == ['network', 'disk'])
check('a log with no start reads none', harness.boot_kinds('') == [])

# The burn-in, then each of the four installs.
SUITE = ['network'] + ['cdrom', 'hd'] * 4
DEVICES = ['network'] + ['cdrom', 'disk'] * 4
result, record = evidence(SUITE)
check('target A boots from the network, then from media then its NVMe disk: accepted', not result.returncode and record['qemuStarts'] == DEVICES,
      result.stderr.strip() or str(record))

# A start from the wrong device fails the phase. The QEMU log stays private, so
# the message names each start's devices with a boot index.
BOOT_DEVICES = {'network': 'e1000=1 nvme=2', 'cdrom': 'ide-cd=1 nvme=2', 'hd': 'nvme=2', 'usb': 'usb-storage=1 nvme=2'}
for name, start, boot, read in (('the burn-in boots from a USB drive', 0, 'usb', 'unknown'),
                                ('the first install starts from the disk', 1, 'hd', 'disk')):
    boots = SUITE[:start] + [boot] + SUITE[start + 1:]
    result, record = evidence(boots)
    got = DEVICES[:start] + [read] + DEVICES[start + 1:]
    shown = 'got %s; the devices with a boot index, by start: %s' % (got, [BOOT_DEVICES[b] for b in boots])
    check('%s: refused with %s and the devices of each start' % (name, got), result.returncode and not record and shown in result.stderr,
          result.stderr.strip() or str(record))

if failures:
    print('FAIL media tests:\n  ' + '\n  '.join(failures))
    sys.exit(1)
print('PASS media tests')
