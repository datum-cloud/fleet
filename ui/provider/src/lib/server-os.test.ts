import { describe, expect, it } from 'vitest';
import type { MachineOperatingSystem } from '../../../shared/fleet-api';
import { readOsStatus } from '../../../shared/machine-status';
import { osRow } from './server-os';

// Synthetic images and installs only.
const DEBIAN = { name: 'debian-12-20261215', displayName: 'Debian 12', buildDate: '2026-12-15' };
const UBUNTU = { name: 'ubuntu-24-04-20261201', displayName: 'Ubuntu 24.04', buildDate: '2026-12-01' };
const row = (os: MachineOperatingSystem) => osRow(readOsStatus(os, 'staff'));

describe('osRow: the Lifecycle card\'s OS row', () => {
  it('reads an installed image with its build and when', () => {
    expect(row({ state: 'Installed', current: { installationRef: { name: 'i1' }, image: DEBIAN, installedAt: '2026-12-10T09:00:00Z' } }))
      .toEqual({ kind: 'installed', label: 'Debian 12', build: '15 Dec build', installedAt: '2026-12-10T09:00:00Z', name: DEBIAN.name });
  });

  it('reads the attempt while an install replaces an OS', () => {
    expect(row({ state: 'Reinstalling', current: { installationRef: { name: 'i1' }, image: UBUNTU }, attempt: { installationRef: { name: 'i2' }, image: DEBIAN } }))
      .toEqual({ kind: 'text', text: 'Reinstalling Debian 12' });
    expect(row({ state: 'Installing', current: { installationRef: { name: 'i1' }, image: UBUNTU }, attempt: { installationRef: { name: 'i2' }, image: DEBIAN } }))
      .toEqual({ kind: 'text', text: 'Installing Debian 12' });
  });

  it('reads a first install as not installed yet, so the row does not repeat the banner', () => {
    expect(row({ state: 'Installing', attempt: { installationRef: { name: 'i1' }, image: DEBIAN } })).toEqual({ kind: 'text', text: 'Not installed yet' });
    expect(row({ state: 'Waiting', attempt: { installationRef: { name: 'i1' }, image: DEBIAN } })).toEqual({ kind: 'text', text: 'Not installed yet' });
    expect(row({ state: 'NotInstalled' })).toEqual({ kind: 'text', text: 'Not installed yet' });
  });

  it('reads Unknown, with why, after an outcome that may have changed the disk', () => {
    expect(row({ state: 'Unknown', current: { installationRef: { name: 'i1' }, image: UBUNTU }, lastFailure: { installationRef: { name: 'i2' }, image: DEBIAN, outcome: 'Failed' } }))
      .toEqual({ kind: 'text', text: 'Unknown', tip: 'Install failed. The disk may have changed.' });
    expect(row({ state: 'Unknown' })).toEqual({ kind: 'text', text: 'Unknown', tip: 'The disk may have changed.' });
  });

  it('reads Unknown, as not recorded, without a Machine\'s OS', () => {
    expect(osRow(undefined)).toEqual({ kind: 'text', text: 'Unknown', tip: "The server's OS is not recorded yet." });
  });
});
