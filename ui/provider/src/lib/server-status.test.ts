import { describe, expect, it } from 'vitest';
import { summary } from '../test/server-status';
import { fixtureServerStatuses, FIXTURE_NOW } from './server-status-fixtures';
import { serverVerdict } from './server-facets';
import { indexServerStatuses, releaseStopped, serverState, STAGE_ORDER, SUMMARY_MAX_AGE_MS, summaryForCapacity, summaryForDevice, withContestedSlot } from './server-status';

const NOW = Date.parse('2026-12-08T12:00:00Z');
const labels = (name: string) => ({ 'example-project': 'Example Org / Example Project' })[name] ?? name;

describe('serverState', () => {
  it('shows the summary as written: stage, health, reason, next step and reason codes', () => {
    const view = serverState(summary({ name: 'srv' }, { stage: 'Qualified', health: 'NeedsAction', summary: 'It has no Location, so no Machine can be given it.', next: 'Set its Location', reasons: [{ reason: 'NoLocation', message: 'It has no Location, so no Machine can be given it.' }] }, NOW), { now: NOW });
    expect(view).toMatchObject({ stage: 'Qualified', stageLabel: 'Qualified', health: 'NeedsAction', label: 'Needs action', tone: 'attention', reason: 'It has no Location, so no Machine can be given it.', next: 'Set its Location', raw: ['NoLocation: It has no Location, so no Machine can be given it.'] });
  });

  it('colours only a server anyone can buy now green; one in use or reserved stays grey', () => {
    expect(serverState(summary({ name: 'a' }, { stage: 'Offered' }, NOW), { now: NOW }).tone).toBe('positive');
    expect(serverState(summary({ name: 'a' }, { stage: 'Offered', reservedFor: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: 'p' } }, NOW), { now: NOW }).tone).toBe('neutral');
    expect(serverState(summary({ name: 'a' }, { stage: 'InUse' }, NOW), { now: NOW })).toMatchObject({ tone: 'neutral', stageLabel: 'In use' });
  });

  it('names projects by their labels, as the summary carries resource names only', () => {
    const view = serverState(summary({ name: 'a' }, { stage: 'InUse', summary: 'Used by web-01 in example-project.', heldBy: { type: 'Customer', summary: 'example-project', project: 'example-project', allocationPhase: 'Active' } }, NOW), { now: NOW, projectLabel: labels });
    expect(view).toMatchObject({ reason: 'Used by web-01 in Example Org / Example Project.', heldBy: 'Customer', heldBySummary: 'Example Org / Example Project', allocationPhase: 'Active' });
  });

  it('reads a summary the projector has not refreshed as Unknown, keeping its stage and last word as detail', () => {
    const old = summary({ name: 'a' }, { stage: 'Offered', summary: 'Free for any project with an offering for its pool.' }, NOW - SUMMARY_MAX_AGE_MS - 60_000);
    expect(serverState(old, { now: NOW })).toMatchObject({ stage: 'Offered', health: 'Unknown', tone: 'neutral', reason: 'Fleet last summarised this server 3 min ago, so its state now is not known.', raw: ['Last summary: Free for any project with an offering for its pool.'] });
    expect(serverState(old, { now: NOW }).next).toBeUndefined();
  });

  it('files a server under its problem, not under the state that comes first', () => {
    const fault = { reason: 'BMCSystemUnanswered', message: 'The management controller answers, but not for the server itself.' };
    const read = (health: 'OK' | 'NeedsAction', ...reasons: { reason: string; message: string }[]) => serverState(summary({ name: 'a' }, { stage: 'Qualified', health, reasons }, NOW), { now: NOW });
    const say = (reason: string) => ({ reason, message: 'Its state.' });
    for (const state of ['Available', 'AllocationDisabled', 'NotRegistered', 'Adopted', 'ExternalWorkload', 'WaitingForDrive', 'Recovering']) expect(read('NeedsAction', say(state), fault).reasonCode).toBe('BMCSystemUnanswered');
    expect(read('OK', say('AllocationDisabled')).reasonCode).toBe('AllocationDisabled');
    // The fault comes last, so a release that stopped still reads as stopped.
    expect(releaseStopped(read('NeedsAction', say('Releasing'), say('NotACustomer'), fault))).toBe(true);
    // So does one whose staff recovery failed or was deleted.
    expect(releaseStopped(read('NeedsAction', say('RecoveryFailed'), say('IdentityChanged')))).toBe(true);
    // While Fleet may be working on the server its BMC is not to be reset yet.
    const next = (step: string) => serverState(summary({ name: 'a' }, { stage: 'Offered', health: 'NeedsAction', next: step, reasons: [say('Available'), fault] }, NOW), { now: NOW });
    expect(next('Reset the BMC')).toMatchObject({ resetBMC: 'BMCSystemUnanswered' });
    for (const step of ['Wait until DeviceWipe w-1 has ended, then reset the BMC', 'Check that no wipe or erase still runs on the BMC, then reset the BMC']) {
      const waits = next(step);
      expect([waits.resetBMC, waits.waitBMC]).toEqual([undefined, 'BMCSystemUnanswered']);
    }
    // A recovery deals with what stopped the release, so that no longer counts.
    const recovering = read('NeedsAction', say('Recovering'), say('WipeFailed'), fault);
    expect([recovering.reasonCode, releaseStopped(recovering)]).toEqual(['BMCSystemUnanswered', false]);
    expect(serverVerdict({ state: read('NeedsAction', say('Reclaiming'), fault) })).toMatchObject({ operation: 'reclaiming', reason: 'BMCSystemUnanswered' });
  });

  it('says why there is no summary, never reading a server as fine without one', () => {
    expect(serverState(undefined, { missing: 'pending' })).toMatchObject({ stageLabel: '—', health: 'Unknown', reason: 'Fleet’s server summary has not been read yet.' });
    expect(serverState(undefined, { missing: 'unreadable' }).reason).toBe('Fleet’s server summaries could not be read.');
    expect(serverState(undefined).reason).toBe('Fleet has not written a summary for this server yet.');
  });
});

describe('indexServerStatuses', () => {
  it('finds a summary by its sale record and by its Device, in their namespace', () => {
    const one = summary({ name: 'capacity-1', namespace: 'default', device: 'device-1' }, { stage: 'Offered' });
    const index = indexServerStatuses([one]);
    expect(summaryForCapacity(index, { namespace: 'default', name: 'capacity-1' })).toBe(one);
    expect(summaryForCapacity(index, { namespace: 'other', name: 'capacity-1' })).toBeUndefined();
    expect(summaryForDevice(index, { metadata: { namespace: 'default', name: 'device-1' } })).toBe(one);
  });
});

describe('preview summaries', () => {
  it('read as fresh whenever the preview loads', () => {
    const now = Date.parse(FIXTURE_NOW) + 30 * 86_400_000;
    const statuses = fixtureServerStatuses(now);
    expect(statuses.length).toBeGreaterThan(0);
    expect(statuses.every((s) => serverState(s, { now }).health === s.status!.health)).toBe(true);
  });

  it('reach the stages the preview is there to show', () => {
    const stages = new Set(fixtureServerStatuses().map((s) => s.status!.stage));
    expect(STAGE_ORDER.filter((stage) => stages.has(stage))).toEqual(['Planned', 'Received', 'Racked', 'Reachable', 'Qualified', 'Offered', 'InUse', 'Releasing', 'Retired']);
  });
});

describe('withContestedSlot', () => {
  const message = 'Device server-2 is also recorded at the slot.';
  const state = serverState(summary({ name: 'srv' }, { stage: 'Offered' }, NOW), { now: NOW });

  it('keeps the state and adds Fleet\'s message and a warning for a contested slot', () => {
    const contested = withContestedSlot(state, { reason: 'SlotContested', message });
    expect(contested).toMatchObject({ stage: 'Offered', health: state.health, warning: true });
    expect(contested.reason).toBe(`${state.reason} ${message}`);
  });

  it('leaves every other Delivered condition alone', () => {
    expect(withContestedSlot(state, { reason: 'Attached' })).toBe(state);
    expect(withContestedSlot(state, undefined)).toBe(state);
  });
});
