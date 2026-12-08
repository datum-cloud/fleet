#!/usr/bin/env python3
"""Read restart-test evidence without treating an I/O error as absence.

Runs inside the lab runtime against a copy of one ext filesystem. Only
metadata is read, apart from the seed's meta-data and the datasource file,
which hold nothing secret: the report token's contents never leave the disk.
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


def read_root(disk, offset, length, read):
    """read(present, run) on a copy of the partition, or None when the
    partition is not an ext filesystem holding a Debian root."""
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
    print('disk probe: readable root, present files, absent files and seed modes verified')


if __name__ == '__main__':
    if sys.argv[1:] == ['--self-test']:
        self_test()
    elif sys.argv[1:2] == ['--seed']:
        print(json.dumps(seed_files(sys.argv[2], int(sys.argv[3]), int(sys.argv[4]))))
    else:
        print(json.dumps(report_files(sys.argv[1], int(sys.argv[2]), int(sys.argv[3]))))
