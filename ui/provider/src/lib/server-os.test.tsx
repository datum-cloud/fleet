import { readFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { describe, expect, it } from 'vitest';
import { DISK_OS_REASON_WORDS } from '../../../shared/wording';
import { diskReasonTip, osRow, type OsRowInput } from './server-os';
import type { RawDiskOperatingSystem, RawServerStatus } from './server-status';

// Synthetic images and operations only.
const DEBIAN = { name: 'debian-12-20261215', displayName: 'Debian 12', buildDate: '2026-12-15' };
const AT = '2026-12-10T09:00:00Z';

function summary(operatingSystem: RawDiskOperatingSystem | undefined, operation?: { kind: string; name: string; phase?: string }): RawServerStatus {
  return {
    metadata: { name: 'node7', namespace: 'default' },
    status: { stage: 'Offered', health: 'OK', heldBy: { type: 'None' }, computedAt: AT, ...(operatingSystem && { operatingSystem }), ...(operation && { operation }) },
  };
}
const row = (os: RawDiskOperatingSystem | undefined, extra: Partial<OsRowInput> = {}) => osRow({ summary: summary(os), current: true, missing: 'none', ...extra });

// The API's reason codes, read from the Go types, so a new one cannot go without a sentence.
const TYPES = join(dirname(fileURLToPath(new URL(import.meta.url, 'file:///'))), '..', '..', '..', '..', 'internal', 'api', 'operations', 'v1alpha1', 'types.go');
const API_REASONS = [...readFileSync(TYPES, 'utf8').matchAll(/DiskOSReason = "(\w+)"/g)].map((match) => match[1]);

describe('osRow: the Lifecycle card\'s OS row, from the boot disk record', () => {
  it('reads an installed image by its label and build, with when, and the exact image only for the tooltip', () => {
    expect(row({ state: 'Installed', image: DEBIAN, installedAt: AT, operation: { kind: 'DeviceInstallation', name: 'install-1', fence: 4 }, since: AT }))
      .toEqual({ kind: 'installed', label: 'Debian 12', build: '15 Dec build', installedAt: AT, name: DEBIAN.name });
  });

  it('reads an image recorded without a label or build date by neither', () => {
    expect(row({ state: 'Installed', image: { name: DEBIAN.name }, installedAt: AT })).toEqual({ kind: 'installed', installedAt: AT, name: DEBIAN.name });
  });

  it('reads Installed with no image as Unknown, never as an image', () => {
    expect(row({ state: 'Installed' })).toEqual({ kind: 'text', text: 'Unknown', tip: DISK_OS_REASON_WORDS.reasons.ImageNotRecorded });
  });

  it('reads a proven wipe as Not installed', () => {
    expect(row({ state: 'NotInstalled', since: AT })).toEqual({ kind: 'text', text: 'Not installed' });
  });

  it('reads an adopted server as Existing system, saying Datum did not install it', () => {
    expect(row({ state: 'ExistingSystem', adoption: { allocation: 'allocation-a' } })).toEqual({ kind: 'text', text: 'Existing system', tip: 'Datum did not install it.' });
  });

  it('reads Not recorded yet when nothing recorded the disk, and for a summary from before the record', () => {
    const notRecorded = { kind: 'text', text: 'Not recorded yet', tip: 'No install or wipe has recorded this disk yet.' };
    expect(row({ state: 'Unknown', reason: 'NotRecorded' })).toEqual(notRecorded);
    expect(row(undefined)).toEqual(notRecorded);
  });

  it.each(API_REASONS.filter((reason) => reason !== 'NotRecorded'))('reads Unknown with one plain sentence for %s', (reason) => {
    const read = row({ state: 'Unknown', reason });
    expect(read).toEqual({ kind: 'text', text: 'Unknown', tip: DISK_OS_REASON_WORDS.reasons[reason] });
    if (read.kind !== 'text') throw new Error('not text');
    expect(read.tip).toMatch(/^[A-Z][^.]*\.$/);
    expect(read.tip).not.toMatch(/Fleet/);
  });

  it('has a sentence for every reason the API names, and for no other', () => {
    expect(API_REASONS).toContain('DrivesChanged');
    expect(Object.keys(DISK_OS_REASON_WORDS.reasons).sort()).toEqual([...API_REASONS].sort());
  });

  it('reads a reason or a state it does not know as Unknown, never as success', () => {
    expect(row({ state: 'Unknown', reason: 'SomethingNew' })).toEqual({ kind: 'text', text: 'Unknown', tip: DISK_OS_REASON_WORDS.other });
    expect(row({ state: 'Erased' as RawDiskOperatingSystem['state'] })).toEqual({ kind: 'text', text: 'Unknown', tip: DISK_OS_REASON_WORDS.other });
    expect(diskReasonTip(undefined)).toBe(DISK_OS_REASON_WORDS.other);
  });

  it('reads the banner\'s words while an install or a wipe runs, whatever the record last said', () => {
    const installing = { kind: 'DeviceInstallation', name: 'install-2', phase: 'Dispatched' };
    const installed = { state: 'Installed' as const, image: DEBIAN, installedAt: AT };
    const at = (os: RawDiskOperatingSystem, operation: { kind: string; name: string; phase?: string }, install?: OsRowInput['install']) => osRow({ summary: summary(os, operation), current: true, missing: 'none', install });
    expect(at(installed, installing, { image: 'ubuntu-24-04-20261201', imageLabel: 'Ubuntu 24.04', phase: 'Dispatched' })).toEqual({ kind: 'text', text: 'Reinstalling Ubuntu 24.04', tip: 'ubuntu-24-04-20261201' });
    expect(at({ state: 'ExistingSystem' }, installing)).toEqual({ kind: 'text', text: 'Reinstalling' });
    expect(at({ state: 'NotInstalled' }, installing, { image: DEBIAN.name, imageLabel: 'Debian 12', phase: 'Verifying' })).toEqual({ kind: 'text', text: 'Installing Debian 12', tip: DEBIAN.name });
    expect(at({ state: 'Unknown', reason: 'NotRecorded' }, installing)).toEqual({ kind: 'text', text: 'Installing' });
    // A release's wipe: the record still says Installed, the row does not (#1118).
    expect(at(installed, { kind: 'DeviceWipe', name: 'wipe-1' })).toEqual({ kind: 'text', text: 'Wiping' });
    expect(at(installed, { kind: 'DeviceDiskWipe', name: 'disk-wipe-1' })).toEqual({ kind: 'text', text: 'Wiping' });
    // A power operation does not touch the disk.
    expect(at(installed, { kind: 'DevicePowerOperation', name: 'power-1' })).toMatchObject({ kind: 'installed', label: 'Debian 12' });
  });

  it('keeps the record\'s value while the install waits, as the banner reads it waiting, and reads Installing once it reports a step', () => {
    const installed = { state: 'Installed' as const, image: DEBIAN, installedAt: AT };
    const at = (operation: { kind: string; name: string; phase?: string }, install?: OsRowInput['install']) => osRow({ summary: summary(installed, operation), current: true, missing: 'none', install });
    const pending = { kind: 'DeviceInstallation', name: 'install-2', phase: 'Pending' };
    expect(at(pending)).toMatchObject({ kind: 'installed', label: 'Debian 12' });
    expect(at(pending, { phase: 'Pending', imageLabel: 'Ubuntu 24.04' })).toMatchObject({ kind: 'installed', label: 'Debian 12' });
    // Admitted, no step yet: the banner reads starting, not running.
    expect(at({ ...pending, phase: 'Admitted' })).toMatchObject({ kind: 'installed', label: 'Debian 12' });
    // The list's record is newer than the summary: its phase and step decide.
    expect(at(pending, { phase: 'Dispatched', imageLabel: 'Ubuntu 24.04' })).toEqual({ kind: 'text', text: 'Reinstalling Ubuntu 24.04' });
    expect(at({ ...pending, phase: 'Dispatched' }, { phase: 'Pending' })).toMatchObject({ kind: 'installed', label: 'Debian 12' });
    expect(at(pending, { phase: 'Admitted', progress: { step: 'WritingImage', stepStartedAt: AT } })).toEqual({ kind: 'text', text: 'Reinstalling' });
  });

  it('shows nothing while the summary loads', () => {
    expect(osRow({ current: false, missing: 'pending' })).toEqual({ kind: 'loading' });
  });

  it('reads Unknown, never the record, when the summary cannot be read, is missing or is out of date', () => {
    expect(osRow({ current: false, missing: 'unreadable' })).toEqual({ kind: 'text', text: 'Unknown', tip: "This server's details could not be read." });
    expect(osRow({ current: false, missing: 'none' })).toEqual({ kind: 'text', text: 'Unknown', tip: "This server's details are out of date." });
    expect(osRow({ summary: summary({ state: 'Installed', image: DEBIAN, installedAt: AT }), current: false, missing: 'none' })).toEqual({ kind: 'text', text: 'Unknown', tip: "This server's details are out of date." });
  });
});
