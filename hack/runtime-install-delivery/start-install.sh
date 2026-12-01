#!/bin/sh
set -eu
test "$(findmnt -n -o FSTYPE --target /run)" = tmpfs
mount -o remount,exec /run
exec /usr/bin/python3 -I /opt/fleet/runtime-install-delivery/load-medium.py install
