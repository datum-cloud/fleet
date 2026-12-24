import { describe, expect, it } from 'vitest';
import type { Device } from '../../../shared/fleet-api';
import type { CapacityTableRow } from '../components/capacity-table';
import type { MachineOffering, MachineProfile } from '../types';
import { rowHardware } from './capacity-list';

// Synthetic records only.
const profiles = [{ name: 'general-purpose-128c-1152g', spec: { cpu: { architecture: 'amd64', cores: 128 }, memory: { capacity: '1152Gi' } } }] as unknown as MachineProfile[];
const offering = (reservedOnly: boolean) => ({ name: 'example-metal', label: 'example-metal', allowedProfiles: ['general-purpose-128c-1152g'], customProfiles: false, consoleModes: [], powerControl: true, capacityNamespace: 'default', capacityPool: 'example-pool', reservedOnly }) as MachineOffering;
const row = (extra: Partial<CapacityTableRow> = {}) => ({ name: 'cap1', namespace: 'default', pool: 'example-pool', ...extra }) as CapacityTableRow;
const device = (processors?: { model: string; cores: number }, memoryMiB = 1152 * 1024) => ({
  metadata: { name: 'node7', namespace: 'default' },
  spec: { claimRef: { name: 'node7' }, identity: { model: 'EX-1000' } },
  status: { discovery: { inventory: { systems: [{ id: 'Self', processors, memoryMiB }] } } },
}) as unknown as Device;
const bmc = device({ model: 'AMD EPYC 9745 128-Core Processor', cores: 128 });

describe('rowHardware', () => {
  it('matches a profile on the BMC\'s report while commissioning has reported no hardware', () => {
    const summary = rowHardware(row({ hardware: { cpu: {}, memory: {} } }), bmc, {}, { profiles, offerings: [offering(false)] });
    expect(summary.profile).toEqual({ name: 'general-purpose-128c-1152g', expected: false, bmc: true });
  });

  it('matches on the reported hardware once there is any, and never falls back to the BMC', () => {
    const fits = rowHardware(row({ hardware: { cpu: { architecture: 'amd64', cores: 128 }, memory: { capacity: '1152Gi' } } }), bmc, {}, { profiles, offerings: [offering(false)] });
    expect(fits.profile).toEqual({ name: 'general-purpose-128c-1152g', expected: false });
    const misfit = rowHardware(row({ hardware: { cpu: { architecture: 'amd64', cores: 64 }, memory: { capacity: '512Gi' } } }), bmc, {}, { profiles, offerings: [offering(false)] });
    expect(misfit.profile).toBeUndefined();
  });

  it('names none when no offering sells the server, or the BMC\'s report does not fit', () => {
    expect(rowHardware(row(), bmc, {}, { profiles, offerings: [offering(true)] }).profile).toBeUndefined();
    expect(rowHardware(row(), device({ model: 'AMD EPYC 9745 128-Core Processor', cores: 128 }, 512 * 1024), {}, { profiles, offerings: [offering(false)] }).profile).toBeUndefined();
    expect(rowHardware(row(), device({ model: 'Example EX-7313', cores: 128 }), {}, { profiles, offerings: [offering(false)] }).profile).toBeUndefined();
  });
});
