#!/usr/bin/env python3
"""Read restart-test evidence without treating an I/O error as absence.

Runs inside the lab runtime against a copy of one ext filesystem. Only
metadata is read, apart from the seed's meta-data, the image's cloud-init
config, /etc/hostname and cloud-init's instance ID, which hold nothing
secret. Of cloud-init's status and result files only the datasource name
and error counts leave: the report token's contents never leave the disk.
"""
import json
import os
import pathlib
import re
import subprocess
import sys
import tempfile

REPORT_FILES = ('/etc/fleet/report.json', '/etc/systemd/system/multi-user.target.wants/fleet-first-boot-report.service')
# The seed every installation writes (internal/osinstall/seed.go), and the
# files whose content the probe returns. user-data and report.json are read
# for their mode only: a later installation may put a secret in either.
SEED_DIR = '/var/lib/cloud/seed/nocloud'
DATASOURCE = '/etc/cloud/cloud.cfg.d/99-fleet-datasource.cfg'
SEED_FILES = (SEED_DIR, SEED_DIR + '/meta-data', SEED_DIR + '/user-data', SEED_DIR + '/network-config', DATASOURCE)
SEED_CONTENT = (SEED_DIR + '/meta-data', DATASOURCE)
# What the installed OS's first boot leaves on the root.
CLOUD_CFG = '/etc/cloud/cloud.cfg'
CLOUD_CFG_D = '/etc/cloud/cloud.cfg.d'
DS_IDENTIFY = '/etc/cloud/ds-identify.cfg'
CLOUD_DATA = '/var/lib/cloud/data'


def stat_present(result, path):
    """True for an inode, False only for debugfs's explicit missing path."""
    errors = [line.strip() for line in result.stderr.splitlines()
              if line.strip() and not re.fullmatch(r'debugfs \S+ \([^)]+\)', line.strip())]
    if result.returncode == 0:
        if not errors and re.match(r'^Inode: [1-9][0-9]*\s', result.stdout):
            return True
        if not result.stdout.strip() and errors == [path + ': File not found by ext2_lookup']:
            return False
    raise RuntimeError('cannot establish whether %s exists on the installed root' % path)


def stat_mode(result, path):
    """The permission bits debugfs reports for path, as an octal string."""
    if not stat_present(result, path):
        raise RuntimeError('%s is not on the installed root' % path)
    found = re.search(r'\bMode:\s+0?([0-7]{3,4})\b', result.stdout)
    if not found:
        raise RuntimeError('debugfs reported no mode for %s' % path)
    return '%04o' % (int(found.group(1), 8) & 0o7777)


def debugfs(image, request):
    return subprocess.run(['debugfs', '-c', '-R', request, str(image)], capture_output=True, text=True,
                          env=dict(os.environ, LC_ALL='C'))


def read_root(disk, offset, length, read, replay=False):
    """read(present, run) on a copy of the partition, or None when the
    partition is not an ext filesystem holding a Debian root. replay
    replays the copy's journal first, for a root a running guest writes."""
    with open(disk, 'rb') as source:
        source.seek(offset + 1024 + 56)
        magic = source.read(2)
    if len(magic) != 2:
        raise RuntimeError('could not read the partition superblock')
    if magic != b'\x53\xef':
        return None  # EFI and BIOS boot partitions are not ext filesystems.
    with tempfile.TemporaryDirectory(prefix='fleet-root-') as work:
        image = pathlib.Path(work) / 'partition'
        subprocess.run(['dd', 'if=' + disk, 'of=' + str(image), 'bs=4M',
                        'iflag=skip_bytes,count_bytes', 'skip=' + str(offset),
                        'count=' + str(length), 'status=none'], check=True,
                       capture_output=True, text=True)
        if image.stat().st_size != length:
            raise RuntimeError('the partition copy is incomplete')
        if replay:
            fsck = subprocess.run(['e2fsck', '-E', 'journal_only', '-y', str(image)], capture_output=True, text=True,
                                  env=dict(os.environ, LC_ALL='C'))
            if fsck.returncode not in (0, 1):
                raise RuntimeError('could not replay the journal of the partition copy (e2fsck exit %d)' % fsck.returncode)

        def run(request):
            return debugfs(image, request)

        def present(path):
            return stat_present(run('stat ' + path), path)

        if not present('/etc/debian_version'):
            return None
        return read(present, run)


def report_files(disk, offset, length):
    return read_root(disk, offset, length, lambda present, run: [path for path in REPORT_FILES if present(path)])


def seed_files(disk, offset, length):
    """Each seed file's mode, and the content of those in SEED_CONTENT."""
    def read(present, run):
        out = {}
        for path in SEED_FILES:
            entry = {'mode': stat_mode(run('stat ' + path), path)}
            if path in SEED_CONTENT:
                result = run('cat ' + path)
                errors = [line for line in result.stderr.splitlines()
                          if line.strip() and not re.fullmatch(r'debugfs \S+ \([^)]+\)', line.strip())]
                if result.returncode or errors:
                    raise RuntimeError('could not read %s' % path)
                entry['data'] = result.stdout
            out[path] = entry
        return out
    return read_root(disk, offset, length, read)


def cat(run, path):
    """A file's content, or None when debugfs says it is not there."""
    if not stat_present(run('stat ' + path), path):
        return None
    result = run('cat ' + path)
    errors = [line for line in result.stderr.splitlines()
              if line.strip() and not re.fullmatch(r'debugfs \S+ \([^)]+\)', line.strip())]
    if result.returncode or errors:
        raise RuntimeError('could not read %s' % path)
    return result.stdout


def listing(run, path):
    """The names in a directory, from debugfs's ls -p."""
    result = run('ls -p ' + path)
    errors = [line for line in result.stderr.splitlines()
              if line.strip() and not re.fullmatch(r'debugfs \S+ \([^)]+\)', line.strip())]
    if result.returncode or errors:
        raise RuntimeError('could not list %s' % path)
    names = []
    for line in result.stdout.splitlines():
        fields = line.split('/')
        if len(fields) >= 7 and fields[5] not in ('.', '..', ''):
            names.append(fields[5])
    if not names:
        raise RuntimeError('debugfs listed nothing in %s' % path)
    return sorted(names)


def datasource_lines(text):
    return [line.strip() for line in (text or '').splitlines() if re.match(r'^\s*datasource_list\s*:', line)]


def json_or_none(text, path):
    if text is None:
        return None
    try:
        return json.loads(text)
    except ValueError:
        raise RuntimeError('%s is not JSON' % path)


def booted_state(disk, offset, length):
    """What the installed OS's first boot left on the root: the image's
    cloud-init config files and which of them set datasource_list,
    /etc/hostname, cloud-init's instance ID, and from its status and result
    files the datasource and error counts only. result is None until
    cloud-init's final stage has ended."""
    def read(present, run):
        names = listing(run, CLOUD_CFG_D)
        sets = {}
        for path in [CLOUD_CFG] + [CLOUD_CFG_D + '/' + n for n in names if n.endswith('.cfg')]:
            lines = datasource_lines(cat(run, path))
            if lines:
                sets[path] = lines
        hostname = cat(run, '/etc/hostname')
        instance = cat(run, CLOUD_DATA + '/instance-id')
        result = json_or_none(cat(run, CLOUD_DATA + '/result.json'), 'result.json')
        status = json_or_none(cat(run, CLOUD_DATA + '/status.json'), 'status.json')
        out = {'cloudCfgD': names, 'dsIdentifyCfg': present(DS_IDENTIFY), 'datasourceList': sets,
               'hostname': hostname.strip() if hostname is not None else None,
               'instanceID': instance.strip() if instance is not None else None, 'result': None, 'status': None}
        if result is not None:
            v1 = result.get('v1') or {}
            out['result'] = {'datasource': v1.get('datasource'), 'errors': len(v1.get('errors') or [])}
        if status is not None:
            v1 = status.get('v1') or {}
            stages = {k: len((v or {}).get('errors') or []) for k, v in v1.items() if isinstance(v, dict) and 'errors' in v}
            out['status'] = {'datasource': v1.get('datasource'), 'stageErrors': stages,
                             'recoverableErrors': any(isinstance(v, dict) and 'recoverable_errors' in v for v in v1.values())}
        return out
    return read_root(disk, offset, length, read, replay=True)


def self_test():
    """Exercise the runtime's actual tools on disposable, synthetic ext4 roots."""
    with tempfile.TemporaryDirectory(prefix='fleet-probe-test-') as work:
        root = pathlib.Path(work)
        seed = root / 'seed'
        (seed / 'etc').mkdir(parents=True)
        (seed / 'etc/debian_version').write_text('synthetic\n')
        for armed in (True, False):
            for path in REPORT_FILES:
                entry = seed / path.lstrip('/')
                if armed:
                    entry.parent.mkdir(parents=True, exist_ok=True)
                    entry.write_text('synthetic\n')
                else:
                    entry.unlink()
            image = root / 'root.ext4'
            length = 16 * 1024 * 1024
            with image.open('wb') as output:
                output.truncate(length)
            subprocess.run(['mkfs.ext4', '-q', '-F', '-d', str(seed), str(image)],
                           check=True, capture_output=True, text=True)
            expected = list(REPORT_FILES) if armed else []
            if report_files(str(image), 0, length) != expected:
                raise RuntimeError('disk probe failed its synthetic filesystem check')
        modes = {SEED_DIR: 0o700, SEED_DIR + '/meta-data': 0o644, SEED_DIR + '/user-data': 0o600,
                 SEED_DIR + '/network-config': 0o644, DATASOURCE: 0o644}
        for path, mode in sorted(modes.items()):
            entry = seed / path.lstrip('/')
            if path == SEED_DIR:
                entry.mkdir(parents=True, exist_ok=True)
            else:
                entry.parent.mkdir(parents=True, exist_ok=True)
                entry.write_text('synthetic %s\n' % path)
        for path, mode in modes.items():
            os.chmod(seed / path.lstrip('/'), mode)
        image = root / 'seed.ext4'
        length = 16 * 1024 * 1024
        with image.open('wb') as output:
            output.truncate(length)
        subprocess.run(['mkfs.ext4', '-q', '-F', '-d', str(seed), str(image)],
                       check=True, capture_output=True, text=True)
        got = seed_files(str(image), 0, length)
        want = {path: dict({'mode': '%04o' % mode}, **({'data': 'synthetic %s\n' % path} if path in SEED_CONTENT else {}))
                for path, mode in modes.items()}
        if got != want:
            raise RuntimeError('disk probe misread the seed on its synthetic filesystem')
        booted = {'etc/cloud/cloud.cfg': 'datasource_list: [ NoCloud, None ]\n',
                  'etc/cloud/cloud.cfg.d/90_dpkg.cfg': '# from dpkg\ndatasource_list: [ NoCloud, Ec2, None ]\n',
                  'etc/cloud/cloud.cfg.d/README': 'synthetic\n',
                  DATASOURCE.lstrip('/'): 'datasource_list:\n  - NoCloud\n',
                  'etc/hostname': 'synthetic-host\n', 'var/lib/cloud/data/instance-id': 'fleet-0123456789abcdef\n',
                  'var/lib/cloud/data/result.json': '{"v1": {"datasource": "DataSourceNoCloud [seed=/var/lib/cloud/seed/nocloud]", "errors": []}}\n',
                  'var/lib/cloud/data/status.json': '{"v1": {"datasource": "nocloud", "init": {"errors": []}, "modules-final": {"errors": ["x"]}}}\n'}
        for path, data in booted.items():
            entry = seed / path
            entry.parent.mkdir(parents=True, exist_ok=True)
            entry.write_text(data)
        image = root / 'booted.ext4'
        with image.open('wb') as output:
            output.truncate(length)
        subprocess.run(['mkfs.ext4', '-q', '-F', '-d', str(seed), str(image)],
                       check=True, capture_output=True, text=True)
        got = booted_state(str(image), 0, length)
        want = {'cloudCfgD': ['90_dpkg.cfg', '99-fleet-datasource.cfg', 'README'], 'dsIdentifyCfg': False,
                'datasourceList': {CLOUD_CFG: ['datasource_list: [ NoCloud, None ]'],
                                   CLOUD_CFG_D + '/90_dpkg.cfg': ['datasource_list: [ NoCloud, Ec2, None ]'],
                                   DATASOURCE: ['datasource_list:']},
                'hostname': 'synthetic-host', 'instanceID': 'fleet-0123456789abcdef',
                'result': {'datasource': 'DataSourceNoCloud [seed=/var/lib/cloud/seed/nocloud]', 'errors': 0},
                'status': {'datasource': 'nocloud', 'stageErrors': {'init': 0, 'modules-final': 1}, 'recoverableErrors': False}}
        if got != want:
            raise RuntimeError('disk probe misread first-boot state on its synthetic filesystem: %r' % got)
    print('disk probe: readable root, present files, absent files, seed modes and first-boot state verified')


if __name__ == '__main__':
    if sys.argv[1:] == ['--self-test']:
        self_test()
    elif sys.argv[1:2] == ['--booted']:
        print(json.dumps(booted_state(sys.argv[2], int(sys.argv[3]), int(sys.argv[4]))))
    elif sys.argv[1:2] == ['--seed']:
        print(json.dumps(seed_files(sys.argv[2], int(sys.argv[3]), int(sys.argv[4]))))
    else:
        print(json.dumps(report_files(sys.argv[1], int(sys.argv[2]), int(sys.argv[3]))))
