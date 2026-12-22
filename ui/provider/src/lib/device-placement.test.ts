import { describe, expect, it } from 'vitest';
import { toInventory } from '../inventory';
import { fixturePhysicalClaims, fixturePhysicalDevices, fixturePhysicalRecords } from './fixtures';
import { devicePlacement, equipmentGeometry, equipmentPlacements, placementFacility, reportedPlacementLabel } from './device-placement';
import type { ReportedPlacement } from '../../../shared/fleet-api';
import { zeroUInRack } from './device-depth';
import { zeroUPlacements } from './rack-faces';
import { FIXTURE_NAMES, fixtureInventory } from './inventory-fixtures';

const report: ReportedPlacement = { revision: 1, observedAt: '2026-11-21T00:00:00Z', reason: 'Synthetic survey', reference: 'ticket/synthetic', rackRef: { name: 'rack-01' }, position: 12, height: 4, face: 'rear', fullDepth: true };
const device = { ...fixturePhysicalDevices[0], spec: { ...fixturePhysicalDevices[0].spec, reportedPlacement: report } };
const inventory = toInventory(fixturePhysicalClaims, [device], fixturePhysicalRecords);

describe('Device observational placement projection', () => {
  it('prefers the report without changing the claim or inventory inputs', () => {
    const before = JSON.stringify(inventory);
    const entry = devicePlacement(device, inventory)!;
    expect(entry.basis).toBe('Reported placement');
    expect(entry.placement.position).toBe(12);
    expect(entry.placement.face).toBe('rear');
    expect(JSON.stringify(inventory)).toBe(before);
    expect(equipmentPlacements(inventory).filter(item => item.claim?.metadata.name === device.spec.claimRef.name)).toHaveLength(1);
  });
  it('never borrows geometry from a claim to complete a partial report', () => {
    const partial = { ...device, spec: { ...device.spec, reportedPlacement: { ...report, position: undefined, height: undefined, face: undefined } } };
    const entry = devicePlacement(partial, inventory)!;
    expect(entry.placement.position).toBeUndefined();
    expect(equipmentGeometry(entry, fixturePhysicalRecords[1])).toBeUndefined();
    expect(reportedPlacementLabel(entry, inventory)).toContain('Position not recorded');
  });
  it.each([401, 403, 404, 500])('preserves reports when claims cannot be read (%i)', status => {
    const denied = { ...inventory, issues: { DeviceClaim: { status } } };
    expect(devicePlacement(device, denied)?.claim).toBeUndefined();
    expect(devicePlacement(device, denied)?.basis).toBe('Reported placement');
    expect(devicePlacement(fixturePhysicalDevices[0], denied)).toBeUndefined();
  });
  it('masks denied location names and hides denied devices', () => {
    const denied = { ...inventory, issues: { Rack: { status: 403 }, Facility: { status: 403 } } };
    const label = reportedPlacementLabel(devicePlacement(device, denied)!, denied);
    expect(label).toContain('Rack unavailable');
    expect(label).not.toContain('rack-01');
    expect(placementFacility(report, device.metadata.namespace, denied)).toBeUndefined();
    expect(devicePlacement(device, { ...inventory, issues: { Device: { status: 403 } } })).toBeUndefined();
  });
  it('retains orphan reports and does not infer a missing claim', () => {
    const orphan = toInventory([], [device], fixturePhysicalRecords);
    expect(equipmentPlacements(orphan)[0].kind).toBe('Device');
    expect(equipmentPlacements(orphan)[0].claim).toBeUndefined();
  });
  it('keeps multiple registrations separate without choosing the newest active device', () => {
    const older = { ...fixturePhysicalDevices[0], metadata: { ...device.metadata, name: 'older' } };
    const mixed = toInventory(fixturePhysicalClaims, [older, device], fixturePhysicalRecords);
    const entries = equipmentPlacements(mixed).filter(entry => entry.claim?.metadata.name === device.spec.claimRef.name);
    expect(entries).toHaveLength(2);
    expect(entries.find(entry => entry.kind === 'DeviceClaim')?.devices.map(item => item.metadata.name)).toEqual(['older']);
    expect(entries.every(entry => reportedPlacementLabel(entry, mixed).includes('active device unknown'))).toBe(true);
  });
  it.each([
    { position: 41, height: 4 }, { position: 12.5 }, { height: 0.5 }, { position: undefined }, { height: undefined }, { face: undefined }, { position: 0 }, { height: 0 },
  ])('does not draw unknown, non-integral or out-of-range geometry: %j', fields => {
    const entry = devicePlacement({ ...device, spec: { ...device.spec, reportedPlacement: { ...report, ...fields } } }, inventory)!;
    expect(equipmentGeometry(entry, fixturePhysicalRecords[1])).toBeUndefined();
  });
});

describe('zero-U equipment in a rack', () => {
  const base = fixtureInventory();
  const pdu = [...base.slots.flatMap(slot => slot.devices), ...base.unboundDevices].find(item => item.metadata.name === FIXTURE_NAMES.pdu)!;
  const withReport = (placement: Partial<ReportedPlacement>) => ({ ...pdu, spec: { ...pdu.spec, reportedPlacement: { revision: 1, observedAt: '2026-11-21T00:00:00Z', reason: 'Synthetic survey', reference: 'ticket/synthetic', rackRef: { name: 'example-rack-a01' }, ...placement } } });
  it('reads a rack-only report on a zero-U model as Zero-U', () => {
    const entry = devicePlacement(withReport({}), base)!;
    expect(zeroUInRack(entry, base)).toBe(true);
    expect(reportedPlacementLabel(entry, base)).toMatch(/· 0U · side not recorded$/);
  });
  it('reads a face-only report on a zero-U model as Zero-U with no side, never a missing position', () => {
    const entry = devicePlacement(withReport({ face: 'rear' }), base)!;
    expect(zeroUInRack(entry, base)).toBe(true);
    expect(zeroUPlacements([entry], base)).toEqual({ strips: [], unsided: [entry] });
  });
  it('keeps a rack-only report on a ZeroU plan zero-U when no height is recorded', () => {
    // Neither the Device nor a readable model records a height; the plan alone says zero-U.
    const bare = { ...pdu, spec: { ...pdu.spec, modelShape: undefined, deviceTypeRef: { name: 'example-unknown-model' }, reportedPlacement: withReport({}).spec.reportedPlacement } };
    const plan = { kind: 'DeviceClaim' as const, metadata: { name: pdu.spec.claimRef.name, namespace: pdu.metadata.namespace }, spec: { lifecycle: 'Installation' as const, deviceTypeRef: { name: 'example-unknown-model' }, placement: { scope: 'ZeroU' as const, rackRef: { name: 'example-rack-a01' } } } };
    const inventory = toInventory([plan], [bare], base.physical);
    expect(zeroUInRack(devicePlacement(bare, inventory)!, inventory)).toBe(true);
  });
  it('keeps a 1U Device on a ZeroU plan, reporting only its rack and face, flagged as missing a position', () => {
    const tall = { ...pdu, spec: { ...pdu.spec, modelShape: { heightUnits: 1 }, deviceTypeRef: { name: 'example-unknown-model' }, reportedPlacement: withReport({ face: 'rear' }).spec.reportedPlacement } };
    const plan = { kind: 'DeviceClaim' as const, metadata: { name: pdu.spec.claimRef.name, namespace: pdu.metadata.namespace }, spec: { lifecycle: 'Installation' as const, deviceTypeRef: { name: 'example-unknown-model' }, placement: { scope: 'ZeroU' as const, rackRef: { name: 'example-rack-a01' } } } };
    const inventory = toInventory([plan], [tall], base.physical);
    expect(zeroUInRack(devicePlacement(tall, inventory)!, inventory)).toBe(false);
  });
  it('never reads a reported unit position as zero-U, even on a zero-U model', () => {
    expect(zeroUInRack(devicePlacement(withReport({ position: 12 }), base)!, base)).toBe(false);
  });
  it('needs a recorded height of 0 when no ZeroU plan backs a report with no side', () => {
    // Nothing records a height and the plan is not ZeroU: the position is missing, not zero-U.
    const unknown = { ...pdu, spec: { ...pdu.spec, modelShape: undefined, deviceTypeRef: { name: 'example-unknown-model' }, reportedPlacement: withReport({}).spec.reportedPlacement } };
    const plan = { kind: 'DeviceClaim' as const, metadata: { name: pdu.spec.claimRef.name, namespace: pdu.metadata.namespace }, spec: { lifecycle: 'Installation' as const, deviceTypeRef: { name: 'example-unknown-model' }, placement: { scope: 'RackMembership' as const, rackRef: { name: 'example-rack-a01' } } } };
    const inventory = toInventory([plan], [unknown], base.physical);
    expect(zeroUInRack(devicePlacement(unknown, inventory)!, inventory)).toBe(false);
  });
  it('flags two Devices on one strip, and only on the same face and side', () => {
    const on = (name: string, face: 'front' | 'rear', side: 'left' | 'right') => devicePlacement({ ...withReport({ face, side }), metadata: { ...pdu.metadata, name } }, base)!;
    const { strips } = zeroUPlacements([on('pdu-a', 'rear', 'left'), on('pdu-b', 'rear', 'left'), on('pdu-c', 'front', 'left'), on('pdu-d', 'rear', 'right')], base);
    const conflicts = Object.fromEntries(strips.map(strip => [strip.entry.record.metadata.name, strip.conflicts.length]));
    // Same face and side disagree; left-front versus left-rear and rear-left versus rear-right do not.
    expect(conflicts).toEqual({ 'pdu-a': 1, 'pdu-b': 1, 'pdu-c': 0, 'pdu-d': 0 });
  });
  it('keeps a reported height that contradicts the zero-U model visible', () => {
    const entry = devicePlacement(withReport({ height: 2, face: 'front' }), base)!;
    expect(zeroUInRack(entry, base)).toBe(false);
    expect(reportedPlacementLabel(entry, base)).toMatch(/Position not recorded · 2U · front/);
  });
});
