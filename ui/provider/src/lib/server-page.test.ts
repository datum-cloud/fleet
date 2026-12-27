import { describe, expect, it } from 'vitest';
import { SERVER_PAGE } from '../../../shared/wording';
import { fixtureInventory, inventoryFixture } from './inventory-fixtures';
import { ageWords, deviceVerdict, firmwareRows, isServerDevice, ladder, recordView, uplinkRows, whoFacts } from './server-page';
import type { Device } from '../../../shared/fleet-api';
import { serverState, SUMMARY_MAX_AGE_MS } from './server-status';
import { summary } from '../test/server-status';

const device = (name: string) => inventoryFixture.devices.find(item => item.metadata.name === name)!;

describe('ladder', () => {
  it('marks the stages before the summary stage passed and the rest ahead', () => {
    expect(ladder('Offered').map(step => step.state)).toEqual(['passed', 'passed', 'passed', 'passed', 'passed', 'current', 'ahead', 'ahead', 'ahead']);
    expect(ladder('InUse').find(step => step.state === 'current')?.staff).toBe('In use');
  });

  it('marks no stage without a summary', () => {
    expect(ladder(undefined).every(step => step.state === 'unknown')).toBe(true);
  });
});

describe('whoFacts', () => {
  const label = (name: string) => name === 'example-project-alpha' ? 'Example Org / Alpha' : name;

  it('splits the host label into customer and project', () => {
    const status = summary({ name: 'cap' }, { stage: 'InUse', heldBy: { type: 'Customer', project: 'example-project-alpha', machine: { namespace: 'default', name: 'web-01' }, allocationPhase: 'Active' } });
    const who = whoFacts(status, serverState(status), label);
    expect(who).toMatchObject({ holder: 'Customer', customer: 'Example Org', project: { name: 'example-project-alpha', label: 'Alpha' }, machine: { name: 'web-01', project: 'example-project-alpha' }, allocation: 'Active' });
  });

  it('names the project a releasing server comes from, and no customer', () => {
    const heldBy = { type: 'Release' as const, summary: 'Release', project: 'example-project-alpha', allocationPhase: 'Releasing' };
    const read = (...reasons: string[]) => { const status = summary({ name: 'cap' }, { stage: 'Releasing', heldBy, reasons: reasons.map((reason) => ({ reason })) }); return whoFacts(status, serverState(status), label); };
    expect(read('Releasing')).toMatchObject({ holder: 'Being released', releasedFrom: 'Released by', project: { name: 'example-project-alpha', label: 'Example Org / Alpha' } });
    expect(read('Releasing').customer).toBeUndefined();
    expect(read('Reclaiming').releasedFrom).toBe('Taken back from');
    // Also once the reclaim has stopped, or waits for a drive.
    for (const reason of ['WipeFailed', 'RecoveryFailed', 'WaitingForDrive']) expect(read(reason, 'Reclaiming').releasedFrom).toBe('Taken back from');
  });

  it('says the holder is unknown, never No one, for a missing or stale summary', () => {
    expect(whoFacts(undefined, serverState(undefined), label)).toEqual({ holder: SERVER_PAGE.who.unknown, unknown: SERVER_PAGE.who.unknownReason });
    const stale = summary({ name: 'cap' }, { stage: 'Offered' }, Date.now() - SUMMARY_MAX_AGE_MS - 1000);
    expect(whoFacts(stale, serverState(stale), label).holder).toBe(SERVER_PAGE.who.unknown);
  });
});

describe('isServerDevice', () => {
  it('uses the Servers list test: a server function or model class, not a switch', () => {
    const types = inventoryFixture.physical;
    expect(isServerDevice(device('example-srv-a01-01'), types)).toBe(true);
    expect(isServerDevice(device('example-leaf-a01'), types)).toBe(false);
  });

  describe('fallback for unclassified models', () => {
    const base = device('example-srv-a01-01');
    const model = (spec: Record<string, unknown>) => ({ ...inventoryFixture.physical.find(record => record.kind === 'DeviceType')!, metadata: { name: 'example-model-x', namespace: base.metadata.namespace }, spec }) as (typeof inventoryFixture.physical)[number];
    const on = (model: string, bmc?: string): Device => ({ ...base, spec: { ...base.spec, function: undefined, deviceTypeRef: { name: model }, bmc: bmc ? { ...base.spec.bmc, endpoint: bmc } : undefined } }) as Device;
    const unclassified = [model({ manufacturer: 'Example', model: 'X1' })];
    const aSwitch = [model({ manufacturer: 'Example', model: 'X1', class: 'switch' })];

    it('counts an unclassified model with a BMC endpoint', () => {
      expect(isServerDevice(on('example-model-x', 'https://bmc.example.test'), unclassified)).toBe(true);
    });

    it('counts an unclassified model with a sale record', () => {
      expect(isServerDevice(on('example-model-x'), unclassified, true)).toBe(true);
    });

    it('leaves out an unclassified model with no BMC endpoint and no sale record', () => {
      expect(isServerDevice(on('example-model-x'), unclassified)).toBe(false);
    });

    it('leaves out a model classed as anything but server, even with a BMC endpoint or a sale record', () => {
      expect(isServerDevice(on('example-model-x', 'https://bmc.example.test'), aSwitch)).toBe(false);
      expect(isServerDevice(on('example-model-x', 'https://bmc.example.test'), aSwitch, true)).toBe(false);
    });
  });
});

describe('uplinkRows', () => {
  it('reads unknown, not uncabled, when Cables are denied', () => {
    expect(uplinkRows(device('example-srv-a01-01'), fixtureInventory('cables-denied'))).toBeUndefined();
  });
});

describe('firmwareRows', () => {
  it('names BIOS and NIC as not recorded, and reads the BMC from discovery with its age', () => {
    const rows = firmwareRows(device('example-srv-a01-01'), Date.now());
    expect(rows.find(row => row.part === SERVER_PAGE.hardware.bios)?.version).toBe(SERVER_PAGE.hardware.notRecorded);
    expect(rows.find(row => row.part === SERVER_PAGE.hardware.nic)?.version).toBe(SERVER_PAGE.hardware.notRecorded);
    expect(rows[0].part).toBe(SERVER_PAGE.hardware.bmcFirmware);
  });
});

describe('ageWords', () => {
  it('words an age briefly', () => {
    expect(ageWords(30_000)).toBe('30 s');
    expect(ageWords(4 * 60_000)).toBe('4 min');
    expect(ageWords(3 * 3_600_000)).toBe('3 h');
    expect(ageWords(3 * 86_400_000)).toBe('3 days');
  });
});

describe('recordView: what the records say while the summary is missing', () => {
  const device = (spec: Partial<Device['spec']> = {}, conditions: { type: string; status: 'True' | 'False' }[] = []) =>
    ({ metadata: { name: 'd', namespace: 'default' }, spec: { claimRef: { name: 'c' }, identity: { model: 'm' }, ...spec }, status: { conditions } }) as unknown as Device;
  const passed = { state: 'True' };

  it('follows the projector’s ladder on the same records', () => {
    expect(recordView(device()).stage).toBe('Planned');
    expect(recordView(device({ identity: { model: 'm', serial: 'S1' } })).stage).toBe('Received');
    expect(recordView(device({ identity: { model: 'm', serial: 'S1' }, reportedPlacement: { revision: 1, observedAt: '', reason: '', reference: '', rackRef: { name: 'r' } } })).stage).toBe('Racked');
    expect(recordView(device({}, [{ type: 'Discovered', status: 'True' }, { type: 'Authenticated', status: 'True' }])).stage).toBe('Reachable');
    expect(recordView(device(), { prepared: passed, allocationPolicy: 'Disabled' }).stage).toBe('Qualified');
    expect(recordView(device(), { prepared: passed, allocationPolicy: 'Enabled', location: 'l' }).stage).toBe('Offered');
    expect(recordView(device(), { prepared: passed, allocationPolicy: 'Enabled', location: 'l', machine: 'm1', machinePhase: 'Active' }).stage).toBe('InUse');
    expect(recordView(device(), { machine: 'm1', machinePhase: 'Releasing' }).stage).toBe('Releasing');
    expect(recordView(device({ lifecycle: 'Retired' })).stage).toBe('Retired');
  });

  it('reads a server being released or taken back as held by the release, and one a Machine still holds as held by the customer', () => {
    const view = (binding: object) => { const { stage, holder, machine } = recordView(device(), { machine: 'm1', machineProject: 'p1', ...binding }); return [stage, holder, machine?.releasedFrom]; };
    expect(view({ machinePhase: 'Releasing' })).toEqual(['Releasing', 'Release', 'Released by']);
    expect(view({ machinePhase: 'Active', machineReclaim: 'releasing' })).toEqual(['Releasing', 'Release', 'Taken back from']);
    for (const binding of [{ machinePhase: 'Active' }, { machinePhase: 'Pending' }, { machinePhase: 'Active', machineReclaim: 'refused' }, {}]) expect(view(binding)).toEqual(['InUse', 'Customer', undefined]);
  });

  it('answers sale, holder and qualification from the sale record, and nothing it cannot read', () => {
    const view = recordView(device(), { name: 'cap', prepared: { state: 'False', reason: 'CommissioningFailed' }, allocationPolicy: 'Enabled', pool: 'p', location: 'l' });
    expect(view.sale).toEqual({ name: 'cap', forSale: true, pool: 'p', location: 'l' });
    expect(view.holder).toBe('None');
    expect(view.qualification).toBe('failed');
    // Allocations unread: who holds it is not said.
    expect(recordView(device(), { bindingUnknown: true }).holder).toBeUndefined();
    // No sale record: no sale facts at all.
    expect(recordView(device()).sale).toBeUndefined();
  });
});

describe('deviceVerdict: one stage for the Servers list and the rack', () => {
  // Synthetic records only.
  const device = { metadata: { name: 'example-srv', namespace: 'default' }, spec: { claimRef: { name: 'p' }, identity: { model: 'X', serial: 'SYNTH-1' } } } as unknown as Device;
  const noSummary = { health: 'Unknown' as const, current: false };
  it('follows the allocation as it is released, from records while no summary is current', () => {
    expect(deviceVerdict(noSummary, device, { allocationPolicy: 'Enabled', machine: 'm', machinePhase: 'Active' }).stage).toBe('in-use');
    expect(deviceVerdict(noSummary, device, { allocationPolicy: 'Enabled', machine: 'm', machinePhase: 'Releasing' }).stage).toBe('releasing');
    // Once released, no allocation binds the server: its sale record alone decides.
    expect(deviceVerdict(noSummary, device, { allocationPolicy: 'Enabled', location: 'example-loc', prepared: { state: 'True' } }).stage).toBe('offered');
  });
  it('takes a current summary\'s stage over the records', () => {
    expect(deviceVerdict({ stage: 'Qualified', health: 'OK', current: true }, device, { machine: 'm', machinePhase: 'Active' }).stage).toBe('qualified');
  });
});
