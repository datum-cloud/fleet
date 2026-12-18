import { describe, expect, it } from 'vitest';
import type { Device } from '../../../shared/fleet-api';
import { capacityCell, powerFeedCell } from '../components/inventory-directory-rows';
import { toMachineCapacity, toMachineOffering, type MachineCapacity } from '../types';
import { ApiError } from './api';
import { capacitiesByDevice, capacityUsage, plannedBySlot, USAGE_FILTERS, deviceUsage, isServer, matchesUsage, NOT_CAPACITY, offeringsFor, readFailure, registrationSteps, usageOf } from './device-capacity';
import { FIXTURE_INVENTORY_CAPACITIES, FIXTURE_INVENTORY_OFFERING, FIXTURE_OFFERINGS } from './fixtures';
import { FIXTURE_ALLOCATIONS } from './machine-fixtures';
import { indexServerStatuses, STAGE_LABEL, STAGE_ORDER } from './server-status';
import { fixtureServerStatuses } from './server-status-fixtures';
import { stateOf } from '../test/server-status';
import { FIXTURE_NAMES, fixtureInventory, inventoryFixture } from './inventory-fixtures';

const devices = inventoryFixture.devices;
const named = (name: string) => devices.find(item => item.metadata.name === name)!;
const types = inventoryFixture.physical.filter(item => item.kind === 'DeviceType');
const summaries = indexServerStatuses(fixtureServerStatuses());
const read = { byDevice: capacitiesByDevice(FIXTURE_INVENTORY_CAPACITIES.map(toMachineCapacity), FIXTURE_ALLOCATIONS), error: null, pending: false, summaries, summariesMissing: 'none' as const };
const usage = (name: string) => deviceUsage(named(name), read, devices, {}, types);

const capacity = (patch: Partial<MachineCapacity> = {}): MachineCapacity => ({
  name: 'c', namespace: 'default', device: 'd', allocationPolicy: 'Enabled', location: 'example-location',
  prepared: { state: 'True' }, healthy: { state: 'True' }, available: { state: 'True' }, ...patch,
});

describe('capacityUsage: Fleet\'s summary, as the Servers page shows it', () => {
  it.each([
    ['offered to anyone', stateOf({ stage: 'Offered' }), 'Offered', 'success'],
    ['in use', stateOf({ stage: 'InUse' }), 'In use', 'muted'],
    ['offered, reserved', stateOf({ stage: 'Offered', reservedFor: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: 'p' } }), 'Offered', 'muted'],
    ['needing action', stateOf({ stage: 'Qualified', health: 'NeedsAction' }), 'Qualified', 'warning'],
    ['unknown, never free and grey', stateOf({ stage: 'Offered', health: 'Unknown' }), 'Offered', 'muted'],
  ])('%s', (_, state, label, tone) => {
    expect(capacityUsage(state)).toMatchObject({ label, tone, key: state.stage, health: state.health, state });
  });

  it('reads Unknown without a summary', () => {
    expect(capacityUsage(stateOf({ stage: 'Offered' }))).toMatchObject({ key: 'Offered' });
    const none = capacityUsage({ ...stateOf({ stage: 'Offered' }), stage: undefined, stageLabel: '—', health: 'Unknown', label: 'Unknown' });
    expect(none).toMatchObject({ key: 'unknown', label: 'Unknown', health: 'Unknown' });
  });
});

describe('servers', () => {
  it('is a Device with a BMC endpoint, or one capacity names', () => {
    expect(isServer(named(FIXTURE_NAMES.server))).toBe(true);
    expect(isServer(named(FIXTURE_NAMES.leaf))).toBe(false);
    expect(isServer(named(FIXTURE_NAMES.pdu))).toBe(false);
    expect(isServer(named(FIXTURE_NAMES.patchPanel))).toBe(false);
    expect(isServer(named(FIXTURE_NAMES.leaf), true)).toBe(true);
  });
});

describe('registrationSteps', () => {
  const base = named(FIXTURE_NAMES.registrableServer);
  const variant = (spec: Partial<Device['spec']>): Device => ({ ...base, spec: { ...base.spec, ...spec } });

  it('is empty for a Device the form can register', () => {
    expect(registrationSteps(base, devices)).toEqual([]);
  });

  it('lists every missing identity field as a thing to do, with the form check as the reason', () => {
    expect(registrationSteps(named(FIXTURE_NAMES.unidentifiedServer), devices)).toEqual([
      { todo: 'Record the serial number', reason: 'Both serial and system UUID are required; partial identity is ambiguous' },
      { todo: 'Record the system UUID', reason: 'Both serial and system UUID are required; partial identity is ambiguous' },
    ]);
  });

  it('continues past the first reason', () => {
    const steps = registrationSteps(variant({ lifecycle: 'Decommissioning', identity: { model: 'EX-C1', systemUUID: '00000000-0000-4000-8000-0000000000aa' } }), devices);
    expect(steps.map(step => step.todo)).toEqual(['Set lifecycle to Active', 'Record the serial number']);
    expect(steps[0].reason).toBe('Device is Decommissioning; only an Active Device can be registered');
  });

  it('names a placeholder and a duplicate identity', () => {
    expect(registrationSteps(variant({ identity: { model: 'EX-C1', serial: 'Default String', systemUUID: '00000000-0000-4000-8000-0000000000aa' } }), devices).map(step => step.todo)).toEqual(['Replace the placeholder serial or system UUID']);
    const twin = { ...base, metadata: { ...base.metadata, name: 'example-twin', uid: 'synthetic-twin' } };
    expect(registrationSteps(base, [...devices, twin])).toEqual([{ todo: 'Resolve the duplicate hardware identity', reason: 'Conflicting: another Device shares this hardware identity; resolve the duplicate first' }]);
  });
});

describe('deviceUsage on the preview fixtures', () => {
  it('covers every usage state', () => {
    expect(usageOf(usage(FIXTURE_NAMES.inUseServer))).toMatchObject({ label: 'In use', health: 'NeedsAction', next: 'Retry discovery' });
    expect(usageOf(usage(FIXTURE_NAMES.availableServer))).toMatchObject({ label: 'Offered', health: 'OK', tone: 'success' });
    expect(usageOf(usage(FIXTURE_NAMES.reservedServer))).toMatchObject({ label: 'Offered', health: 'OK', tone: 'muted', reason: 'Only example-project-bravo can use this server.' });
    expect(usageOf(usage(FIXTURE_NAMES.unhealthyServer))).toMatchObject({ label: 'Qualified', health: 'NeedsAction', next: 'Approve the BMC key' });
    expect(usage(FIXTURE_NAMES.registrableServer)).toEqual({ kind: 'none', usage: { ...NOT_CAPACITY, next: 'Register server' }, steps: [] });
    expect(usage(FIXTURE_NAMES.unidentifiedServer)).toMatchObject({ kind: 'none', steps: [{ todo: 'Record the serial number' }, { todo: 'Record the system UUID' }] });
    expect(usage(FIXTURE_NAMES.leaf)).toBeUndefined();
  });

  it('binds the in-use server to its Machine and project', () => {
    const entry = usage(FIXTURE_NAMES.inUseServer);
    expect(entry?.kind === 'capacity' && entry.capacity).toMatchObject({ machine: 'web-01', machineNamespace: 'default', machineProject: 'example-project-alpha', pool: 'example-dc1-metal' });
  });

  it('names fixture capacity only for Devices the preview inventory has', () => {
    const names = new Set(fixtureInventory().slots.flatMap(slot => slot.devices.map(item => item.metadata.name)));
    for (const raw of FIXTURE_INVENTORY_CAPACITIES) if (raw.spec.deviceRef) expect(names).toContain(raw.spec.deviceRef.name);
    for (const name of Object.values(FIXTURE_NAMES)) expect(devices.map(item => item.metadata.name).concat(fixtureInventory().physical.map(item => item.metadata.name))).toContain(name);
  });

  it('reads Unknown while the summaries are not read, or cannot be', () => {
    expect(usageOf(deviceUsage(named(FIXTURE_NAMES.availableServer), { ...read, summaries: undefined, summariesMissing: 'pending' }, devices, {}, types))).toMatchObject({ key: 'unknown', health: 'Unknown', reason: 'Fleet’s server summary has not been read yet.' });
    expect(usageOf(deviceUsage(named(FIXTURE_NAMES.availableServer), { ...read, summaries: indexServerStatuses([]), summariesMissing: 'unreadable' }, devices, {}, types))).toMatchObject({ key: 'unknown', reason: 'Fleet’s server summaries could not be read.' });
  });

  it('is pending, then unreadable without failing the page', () => {
    expect(deviceUsage(named(FIXTURE_NAMES.server), { byDevice: undefined, error: null, pending: true }, devices, {}, types)).toEqual({ kind: 'pending' });
    expect(deviceUsage(named(FIXTURE_NAMES.server), { byDevice: undefined, error: new ApiError(403, 'internal detail'), pending: false }, devices, {}, types)).toEqual({ kind: 'unreadable', denied: true, reason: 'Permission denied (403)' });
    // A non-server is never unreadable: it has no capacity block.
    expect(deviceUsage(named(FIXTURE_NAMES.leaf), { byDevice: undefined, error: new ApiError(500, 'x'), pending: false }, devices, {}, types)).toBeUndefined();
  });

  it('is unreadable, never guessed, for a Device that sets no function while the hardware models are unread', () => {
    expect(deviceUsage(named(FIXTURE_NAMES.leaf), read, devices, {}, undefined)).toMatchObject({ kind: 'unreadable', reason: expect.stringContaining('Hardware models could not be read') });
    // While the models are unread, a Device a sale record names counts as a server.
    expect(deviceUsage(named(FIXTURE_NAMES.availableServer), read, devices, {}, undefined)?.kind).toBe('capacity');
  });

  it('joins capacity only in the inventory namespace', () => {
    expect(capacitiesByDevice([capacity({ namespace: 'fleet-provider', device: FIXTURE_NAMES.availableServer })]).size).toBe(0);
  });
});

describe('filters, offerings and failures', () => {
  it('offers health, then the stages in lifecycle order, between every server and not capacity', () => {
    expect(USAGE_FILTERS.map(filter => filter.label)).toEqual(['All servers', 'Needs action', 'Unknown health', ...STAGE_ORDER.map(key => STAGE_LABEL[key]), 'No sale record']);
  });

  it('matches servers by health and by stage', () => {
    const unhealthy = usageOf(usage(FIXTURE_NAMES.unhealthyServer));
    expect(matchesUsage(unhealthy, 'needs-action')).toBe(true);
    expect(matchesUsage(unhealthy, 'Qualified')).toBe(true);
    expect(matchesUsage(unhealthy, 'servers')).toBe(true);
    expect(matchesUsage(usageOf(usage(FIXTURE_NAMES.availableServer)), 'needs-action')).toBe(false);
    expect(matchesUsage(usageOf(usage(FIXTURE_NAMES.availableServer)), 'Offered')).toBe(true);
    expect(matchesUsage(NOT_CAPACITY, 'not-capacity')).toBe(true);
    expect(matchesUsage(undefined, 'servers')).toBe(false);
    expect(matchesUsage(undefined, '')).toBe(true);
  });

  it('lists the offerings that select the capacity pool in its namespace', () => {
    const offerings = FIXTURE_OFFERINGS.map(toMachineOffering);
    expect(FIXTURE_OFFERINGS).toContainEqual(FIXTURE_INVENTORY_OFFERING);
    expect(offeringsFor({ namespace: 'default', pool: 'example-dc1-metal' }, offerings).map(item => item.label)).toEqual(['Example DC1 metal']);
    expect(offeringsFor({ namespace: 'default', pool: 'central-metal' }, offerings)).toEqual([]);
    expect(offeringsFor({ namespace: 'default' }, offerings)).toEqual([]);
  });

  it('lists a reserved-only offering only while the server is reserved, as it sells the server to that project alone', () => {
    const offerings = FIXTURE_OFFERINGS.map(toMachineOffering);
    const central = { namespace: 'fleet-provider', pool: 'central-metal' };
    expect(offeringsFor(central, offerings).map(item => item.name)).toEqual(['standard-metal']);
    expect(offeringsFor({ ...central, reservedFor: 'example-project-bravo' }, offerings).map(item => item.name)).toEqual(['standard-metal', 'central-metal-reserved']);
  });

  it('says denied versus failed and never repeats the server message', () => {
    expect(readFailure(new ApiError(401, 'secret'))).toEqual({ denied: true, reason: 'Permission denied (401)' });
    expect(readFailure(new ApiError(502, 'secret'))).toEqual({ denied: false, reason: 'Read failed (502)' });
    expect(readFailure(new Error('secret'))).toEqual({ denied: false, reason: 'Read failed' });
  });
});

describe('list cells', () => {
  it('shows capacity as a badge, and unreadable capacity as a muted dash with the reason', () => {
    expect(capacityCell(usage(FIXTURE_NAMES.unhealthyServer))).toMatchObject({ text: 'Qualified · Needs action', badge: 'warning', explain: { reason: 'The management controller\'s TLS key has not been approved.', next: 'Approve the BMC key' } });
    expect(capacityCell(usage(FIXTURE_NAMES.availableServer))).toMatchObject({ text: 'Offered', badge: 'success' });
    // The repeated badge is short; its popover says it in full.
    expect(capacityCell(usage(FIXTURE_NAMES.registrableServer))).toMatchObject({ text: 'No sale record', badge: 'muted', explain: { reason: 'No sale record, so it cannot be sold.', next: 'Register server' } });
    // A next step is done on the Device's page: a capacity state's on its Hardware & management tab.
    const device = { namespace: 'default', name: FIXTURE_NAMES.unhealthyServer };
    expect(capacityCell(usage(FIXTURE_NAMES.unhealthyServer), device)?.explain?.nextOn).toEqual({ ...device, tab: 'hardware' });
    expect(capacityCell(usage(FIXTURE_NAMES.registrableServer), { namespace: 'default', name: FIXTURE_NAMES.registrableServer })?.explain?.nextOn).toEqual({ namespace: 'default', name: FIXTURE_NAMES.registrableServer });
    expect(capacityCell({ kind: 'unreadable', denied: true, reason: 'Permission denied (403)' })).toEqual({ text: '—', muted: true, title: 'Sale state unreadable · Permission denied (403)' });
    expect(capacityCell({ kind: 'pending' })).toEqual({ text: 'Checking', muted: true, title: 'Sale state is still loading.', pending: true });
    expect(capacityCell(undefined)).toBeUndefined();
  });

  it('shows an unknown power feed as a muted dash with each PSU reason, never "?"', () => {
    const inventory = fixtureInventory();
    expect(powerFeedCell(named('example-srv-a02-02'), inventory)).toEqual({ text: '—', muted: true, title: 'Feed unknown\nPSU 1: No cable recorded\nPSU 2: No cable recorded' });
    expect(powerFeedCell(named(FIXTURE_NAMES.server), inventory)).toMatchObject({ text: 'Feed A + Feed B' });
    expect(powerFeedCell(named('example-srv-a01-02'), inventory)).toMatchObject({ text: 'Feed A + —', title: expect.stringContaining('PSU 2: No cable recorded') });
    expect(powerFeedCell(named(FIXTURE_NAMES.patchPanel), inventory)).toBeUndefined();
    expect(powerFeedCell(named(FIXTURE_NAMES.server), { ...inventory, issues: { Cable: { status: 403 } } })).toEqual({ text: '—', muted: true, title: 'Feed unknown · Cable records unavailable' });
  });
});

describe('a Device at a planned capacity\'s slot', () => {
  it('reads as that capacity\'s arrival, never as a server to register', () => {
    const server = named(FIXTURE_NAMES.availableServer);
    const planned = capacity({ name: server.spec.claimRef.name, device: undefined, deviceClaim: server.spec.claimRef.name, planned: true, allocationPolicy: 'Disabled', delivered: { state: 'False', reason: 'Arrived' } });
    const entry = deviceUsage(server, { byDevice: new Map(), bySlot: plannedBySlot([planned]), error: null, pending: false }, devices, {}, types);
    expect(entry).toMatchObject({ kind: 'capacity', capacity: { name: server.spec.claimRef.name }, usage: { key: 'Planned', label: 'Arrived', next: 'Attach server' } });
    // Without a planned capacity at its slot it is still registered on its own.
    expect(deviceUsage(server, { byDevice: new Map(), bySlot: new Map(), error: null, pending: false }, devices, {}, types)?.kind).toBe('none');
  });
});

describe('a Device whose slot is contested', () => {
  const message = 'Device example-other is also recorded at the slot.';
  const contested = () => {
    const map = new Map(read.byDevice);
    const [first] = map.get(FIXTURE_NAMES.availableServer)!;
    map.set(FIXTURE_NAMES.availableServer, [{ ...first, delivered: { state: 'True', reason: 'SlotContested', message } }]);
    return deviceUsage(named(FIXTURE_NAMES.availableServer), { ...read, byDevice: map }, devices, {}, types);
  };

  it('keeps the stage and carries Fleet\'s message and a warning on the Device page and the Devices list', () => {
    const entry = usageOf(contested());
    expect(entry).toMatchObject({ key: 'Offered', state: { warning: true } });
    expect(entry?.reason).toContain(message);
    expect(capacityCell(contested(), { namespace: 'default', name: FIXTURE_NAMES.availableServer })).toMatchObject({ text: 'Offered', explain: { warning: true } });
  });
});
