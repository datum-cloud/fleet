#!/usr/bin/env python3
"""Read restart-test evidence without treating an I/O error as absence.

Runs inside the lab runtime against a copy of one ext filesystem. Only
metadata is read: the report token's contents never leave the disk.
"""
import json
import os
import pathlib
import re
import subprocess
import sys
import tempfile

REPORT_FILES = ('/etc/fleet/report.json', '/etc/systemd/system/multi-user.target.wants/fleet-first-boot-report.service')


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


def report_files(disk, offset, length):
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

        def present(path):
            result = subprocess.run(['debugfs', '-c', '-R', 'stat ' + path, str(image)],
                                    capture_output=True, text=True,
                                    env=dict(os.environ, LC_ALL='C'))
            return stat_present(result, path)

        if not present('/etc/debian_version'):
            return None
        return [path for path in REPORT_FILES if present(path)]


if __name__ == '__main__':
    print(json.dumps(report_files(sys.argv[1], int(sys.argv[2]), int(sys.argv[3]))))
