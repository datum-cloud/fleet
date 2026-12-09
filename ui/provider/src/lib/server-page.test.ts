import { describe, expect, it } from 'vitest';
import { SERVER_PAGE } from '../../../shared/wording';
import { fixtureInventory, inventoryFixture } from './inventory-fixtures';
import { ageWords, firmwareRows, isServerDevice, ladder, uplinkRows, whoFacts } from './server-page';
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

  it('says the holder is unknown, never No one, for a missing or stale summary', () => {
    expect(whoFacts(undefined, serverState(undefined), label)).toEqual({ holder: SERVER_PAGE.who.unknown, unknown: SERVER_PAGE.who.unknownReason });
    const stale = summary({ name: 'cap' }, { stage: 'Offered' }, Date.now() - SUMMARY_MAX_AGE_MS - 1000);
    expect(whoFacts(stale, serverState(stale), label).holder).toBe(SERVER_PAGE.who.unknown);
  });
});

describe('isServerDevice', () => {
  it('uses the Servers list test: a BMC endpoint or a server model, not a switch', () => {
    const devices = inventoryFixture.devices;
    expect(isServerDevice(device('example-srv-a01-01'), devices)).toBe(true);
    expect(isServerDevice(device('example-leaf-a01'), devices)).toBe(false);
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
