#!/usr/bin/env python3
"""Offline stand-in for virt-fw-vars used only by test_adapter_uefi.py: accepts
exactly --inplace FILE --set-boot-uri URI and appends the URI to FILE."""
import os
import sys

args = sys.argv[1:]
if len(args) != 4 or args[0] != '--inplace' or args[2] != '--set-boot-uri':
    print('unexpected arguments: %r' % args, file=sys.stderr)
    sys.exit(2)
if os.environ.get('FAKE_VIRT_FW_VARS_FAIL'):
    print('vars update failed', file=sys.stderr)
    sys.exit(1)
with open(args[1], 'ab') as f:
    f.write(b'\nBootNext=' + args[3].encode() + b'\n')
