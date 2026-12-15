import { describe, expect, it } from 'vitest';
import type { Device } from '../../../shared/fleet-api';
import { capacityCell, powerFeedCell } from '../components/inventory-directory-rows';
import { toMachineCapacity, toMachineOffering, type MachineCapacity } from '../types';
import { ApiError } from './api';
import { capacitiesByDevice, capacityUsage, plannedBySlot, USAGE_FILTERS, deviceUsage, isServer, matchesUsage, NOT_CAPACITY, offeringsFor, readFailure, registrationSteps, usageOf } from './device-capacity';
import { FIXTURE_INVENTORY_CAPACITIES, FIXTURE_INVENTORY_OFFERING, FIXTURE_OFFERINGS } from './fixtures';
import { FIXTURE_ALLOCATIONS } from './machine-fixtures';
import { CAPACITY_STATE_LABEL, CAPACITY_STATE_ORDER, capacityState } from './capacity-state';
import { FIXTURE_NAMES, fixtureInventory, inventoryFixture } from './inventory-fixtures';

const devices = inventoryFixture.devices;
const named = (name: string) => devices.find(item => item.metadata.name === name)!;
const read = { byDevice: capacitiesByDevice(FIXTURE_INVENTORY_CAPACITIES.map(toMachineCapacity), FIXTURE_ALLOCATIONS), error: null, pending: false };
const types = inventoryFixture.physical.filter(item => item.kind === 'DeviceType');
const usage = (name: string) => deviceUsage(named(name), read, devices, {}, types);

const capacity = (patch: Partial<MachineCapacity> = {}): MachineCapacity => ({
  name: 'c', namespace: 'default', device: 'd', allocationPolicy: 'Enabled', location: 'example-location',
  prepared: { state: 'True' }, healthy: { state: 'True' }, available: { state: 'True' }, ...patch,
});

describe('capacityUsage: the Servers page\'s words', () => {
  it.each([
    ['available', capacity(), 'Available', 'success'],
    ['in use by an allocation hold', capacity({ available: { state: 'False', reason: 'Held', message: 'the holder is Allocation' } }), 'In use', 'muted'],
    ['in use by a bound Machine', capacity({ machine: 'web-01', machinePhase: 'Active' }), 'In use', 'muted'],
    ['releasing after its Machine', capacity({ machine: 'web-01', machinePhase: 'Releasing' }), 'Releasing', 'muted'],
    ['reserved', capacity({ reservedFor: 'example-project-bravo' }), 'Reserved', 'muted'],
    ['unhealthy wins over a reservation', capacity({ reservedFor: 'example-project-bravo', healthy: { state: 'False', reason: 'DiscoveryNotCurrent' } }), 'Unhealthy', 'danger'],
    ['disabled', capacity({ allocationPolicy: 'Disabled' }), 'Not for sale', 'muted'],
    ['not ready', capacity({ prepared: { state: 'False', reason: 'NotCommissioned' } }), 'Not ready', 'warning'],
    ['unknown, never free', capacity({ available: { state: 'Unknown' } }), 'Unknown', 'warning'],
  ])('%s', (_, input, label, tone) => {
    expect(capacityUsage(input)).toMatchObject({ label, tone });
  });

  it('is capacityState() itself, with its reason, next step and conditions as the tooltip', () => {
    const input = capacity({ healthy: { state: 'False', reason: 'DiscoveryNotCurrent' } });
    const state = capacityState(input);
    expect(capacityUsage(input)).toMatchObject({ key: state.key, label: state.label, state });
    expect(capacityUsage(input)).toMatchObject({ reason: state.reason, next: state.next, raw: state.raw });
  });

  it('names projects by their labels when given them', () => {
    expect(capacityUsage(capacity({ machine: 'web-01', machinePhase: 'Active', machineProject: 'example-project-alpha' }), { projectLabel: () => 'Example Org / Alpha' }).reason).toMatch(/^Used by web-01 in Example Org \/ Alpha\./);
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
    expect(usageOf(usage(FIXTURE_NAMES.inUseServer))?.label).toBe('In use');
    expect(usageOf(usage(FIXTURE_NAMES.availableServer))?.label).toBe('Available');
    expect(usageOf(usage(FIXTURE_NAMES.reservedServer))?.label).toBe('Reserved');
    expect(usageOf(usage(FIXTURE_NAMES.unhealthyServer))?.label).toBe('Unhealthy');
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

  it('is pending, then unreadable without failing the page', () => {
    expect(deviceUsage(named(FIXTURE_NAMES.server), { byDevice: undefined, error: null, pending: true }, devices, {}, types)).toEqual({ kind: 'pending' });
    expect(deviceUsage(named(FIXTURE_NAMES.server), { byDevice: undefined, error: new ApiError(403, 'internal detail'), pending: false }, devices, {}, types)).toEqual({ kind: 'unreadable', denied: true, reason: 'Permission denied (403)' });
    // A non-server is never unreadable: it has no capacity block.
    expect(deviceUsage(named(FIXTURE_NAMES.leaf), { byDevice: undefined, error: new ApiError(500, 'x'), pending: false }, devices, {}, types)).toBeUndefined();
  });

  it('is unreadable, never guessed, for a Device that sets no function while the hardware models are unread', () => {
    expect(deviceUsage(named(FIXTURE_NAMES.leaf), read, devices, {}, undefined)).toMatchObject({ kind: 'unreadable', reason: expect.stringContaining('Hardware models could not be read') });
    // A Device a sale record names is a server whatever its model says.
    expect(deviceUsage(named(FIXTURE_NAMES.availableServer), read, devices, {}, undefined)?.kind).toBe('capacity');
  });

  it('flags more than one capacity for a Device instead of picking a state', () => {
    const twice = capacitiesByDevice([capacity({ name: 'a', device: FIXTURE_NAMES.availableServer }), capacity({ name: 'b', device: FIXTURE_NAMES.availableServer })]);
    expect(usageOf(deviceUsage(named(FIXTURE_NAMES.availableServer), { byDevice: twice, error: null, pending: false }, devices, {}, types))).toMatchObject({ label: 'Unknown', reason: '2 MachineCapacities name this Device: a, b' });
  });

  it('joins capacity only in the inventory namespace', () => {
    expect(capacitiesByDevice([capacity({ namespace: 'fleet-provider', device: FIXTURE_NAMES.availableServer })]).size).toBe(0);
  });
});

describe('filters, offerings and failures', () => {
  it('offers the Servers page\'s states, in its order, between every server and not capacity', () => {
    expect(USAGE_FILTERS.map(filter => filter.label)).toEqual(['All servers', ...CAPACITY_STATE_ORDER.map(key => CAPACITY_STATE_LABEL[key]), 'No sale record']);
  });

  it('matches servers and the Servers page\'s states', () => {
    const unhealthy = usageOf(usage(FIXTURE_NAMES.unhealthyServer));
    expect(matchesUsage(unhealthy, 'unhealthy')).toBe(true);
    expect(matchesUsage(unhealthy, 'servers')).toBe(true);
    expect(matchesUsage(usageOf(usage(FIXTURE_NAMES.availableServer)), 'unhealthy')).toBe(false);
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
    expect(capacityCell(usage(FIXTURE_NAMES.unhealthyServer))).toMatchObject({ text: 'Unhealthy', badge: 'danger', explain: { reason: expect.any(String) } });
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
    expect(entry).toMatchObject({ kind: 'capacity', capacity: { name: server.spec.claimRef.name }, usage: { key: 'arrived', label: 'Arrived', next: 'Attach server' } });
    // Without a planned capacity at its slot it is still registered on its own.
    expect(deviceUsage(server, { byDevice: new Map(), bySlot: new Map(), error: null, pending: false }, devices, {}, types)?.kind).toBe('none');
  });
});
