import { describe, expect, it } from 'vitest';
import { capacityLabel, collidingLabels, serverRowLabel, condensedName, displayLabel, distinctLabel, humanName, labelWithModel, recordedName, sharedValue, withoutContext, withoutLeadingContext } from './display-names';

describe('recorded names', () => {
  const record = (name: string, displayName?: string, annotations?: Record<string, string>) => ({ metadata: { name, annotations }, spec: { displayName } });

  it('reads spec.displayName, then the display-name annotation, then the description', () => {
    expect(recordedName(record('rack-1', 'Rack A01', { 'kubernetes.io/display-name': 'Other' }))).toBe('Rack A01');
    expect(recordedName(record('project-abc12', ' ', { 'kubernetes.io/display-name': 'Edge', 'kubernetes.io/description': 'Older' }))).toBe('Edge');
    expect(recordedName({ metadata: { name: 'project-abc12', annotations: { 'kubernetes.io/description': 'Older' } } })).toBe('Older');
    expect(recordedName(record('rack-1'))).toBeUndefined();
  });

  it('falls back to the resource name, and never to a generated one for humanName', () => {
    expect(displayLabel(record('importer-0123456789abcdef0123'))).toBe('importer-0123456789abcdef0123');
    expect(humanName(record('importer-0123456789abcdef0123'))).toBeUndefined();
    expect(humanName(record('pdu-a.rack-01', undefined))).toBe('pdu-a.rack-01');
    expect(humanName({ metadata: { name: 'importer-0123456789abcdef0123', annotations: { 'kubernetes.io/display-name': 'Example PDU' } } })).toBe('Example PDU');
  });

  it('keeps a recorded display name that looks generated, such as an asset number', () => {
    expect(humanName(record('importer-0123456789abcdef0123', ' 000000123456 '))).toBe('000000123456');
    expect(humanName(record('rack-1', 'abcdef012345'))).toBe('abcdef012345');
    // A display name that only repeats a generated resource name is still that name.
    expect(humanName(record('importer-0123456789abcdef0123', 'importer-0123456789abcdef0123'))).toBeUndefined();
  });
});

describe('capacityLabel', () => {
  const uid = '0a1b2c3d-0000-4000-8000-000000000001';
  const capacity = { name: 'importer-slot-0123456789abcdef', device: 'importer-0123456789abcdef0123', deviceUID: uid };
  const device = (displayName?: string, deviceUID = uid, name = capacity.device) => ({ metadata: { name, uid: deviceUID }, spec: { displayName } });

  it('names capacity by the display name of the Device it was registered for', () => {
    expect(capacityLabel(capacity, device('Example server 01'))).toBe('Example server 01');
  });

  it('ignores another Device or a later incarnation', () => {
    expect(capacityLabel(capacity, device('Example server 01', 'another-uid'))).toBe(capacity.name);
    expect(capacityLabel(capacity, device('Example server 01', uid, 'other-device'))).toBe(capacity.name);
  });

  it('ignores the Device when the capacity records no incarnation', () => {
    const unpinned = { name: 'example-capacity-01', device: capacity.device };
    expect(capacityLabel(unpinned, device('Example server 01'))).toBe('example-capacity-01');
    expect(capacityLabel({ ...unpinned, name: capacity.name }, device('Example server 01'))).toBe(capacity.name);
  });

  it('keeps a recorded display name that looks generated', () => {
    expect(capacityLabel(capacity, device('000000123456'))).toBe('000000123456');
  });

  it('otherwise uses a human capacity name, then a human Device name, then the capacity name', () => {
    expect(capacityLabel({ name: 'example-capacity-01', device: 'example-server-01' })).toBe('example-capacity-01');
    expect(capacityLabel({ ...capacity, device: 'example-server-01' })).toBe('example-server-01');
    expect(capacityLabel(capacity)).toBe(capacity.name);
    expect(capacityLabel(capacity, device(undefined))).toBe(capacity.name);
  });
});

describe('labels of a Device with no display name', () => {
  const device = (name: string, displayName?: string) => ({ metadata: { name, uid: 'device-uid' }, spec: { displayName, identity: { model: 'EX-1U-C' } } });
  it('names one known only by its inventory ID with its model', () => {
    expect(labelWithModel(device('k7m2x9q4ab'))).toBe('EX-1U-C · k7m2x9q4ab');
  });
  it('leaves a display name and any other resource name as they are', () => {
    expect(labelWithModel(device('k7m2x9q4ab', 'Example server 01'))).toBe('Example server 01');
    expect(labelWithModel(device('example-server-01'))).toBe('example-server-01');
    expect(labelWithModel({ metadata: { name: 'k7m2x9q4ab' }, spec: { displayName: 'Rack A' } })).toBe('Rack A');
    expect(labelWithModel({ metadata: { name: 'k7m2x9q4ab' } })).toBe('k7m2x9q4ab');
  });
  it('names a capacity by its Device\'s ID, not the ID of its slot', () => {
    expect(capacityLabel({ name: 'c3n8w0t5hz', device: 'k7m2x9q4ab', deviceUID: 'device-uid' }, device('k7m2x9q4ab'))).toBe('k7m2x9q4ab');
    expect(capacityLabel({ name: 'c3n8w0t5hz', device: 'k7m2x9q4ab', deviceUID: 'replaced-uid' }, device('k7m2x9q4ab'))).toBe('c3n8w0t5hz');
  });
});

describe('collidingLabels', () => {
  it('finds the labels more than one entry carries', () => {
    expect([...collidingLabels(['Example server 01', 'Example server 02', 'Example server 01'])]).toEqual(['Example server 01']);
    expect(collidingLabels(['a', 'b']).size).toBe(0);
  });

  it('adds the resource name only to a colliding label that is not the name itself', () => {
    const colliding = collidingLabels(['Example server 01', 'Example server 01', 'example-capacity-01', 'example-capacity-01']);
    expect(distinctLabel('Example server 01', 'device-a', colliding)).toBe('Example server 01 · device-a');
    expect(distinctLabel('example-capacity-01', 'example-capacity-01', colliding)).toBe('example-capacity-01');
    expect(distinctLabel('Example server 02', 'device-b', colliding)).toBe('Example server 02');
  });
});

describe('withoutLeadingContext', () => {
  it('drops a leading context and its separator', () => {
    expect(withoutLeadingContext('Example Facility One · Rack A01', 'Example Facility One')).toBe('Rack A01');
    expect(withoutLeadingContext('Leaf a01 / swp1', 'leaf a01')).toBe('swp1');
  });

  it('leaves names that only share a prefix, or would become empty', () => {
    expect(withoutLeadingContext('Rack A010', 'Rack A01')).toBe('Rack A010');
    expect(withoutLeadingContext('Rack A01', 'Rack A01')).toBe('Rack A01');
    expect(withoutLeadingContext('Rack A01', undefined)).toBe('Rack A01');
  });
});

describe('withoutContext', () => {
  it('removes parts the page already states and empty parts', () => {
    expect(withoutContext(['Example Facility One', 'Rack A01', undefined, false, 'U2'], ['example facility one'])).toEqual(['Rack A01', 'U2']);
  });
});

describe('sharedValue', () => {
  it('returns the common value or undefined', () => {
    expect(sharedValue(['IEC C19', 'IEC C19'])).toBe('IEC C19');
    expect(sharedValue(['IEC C19', 'IEC C13'])).toBeUndefined();
    expect(sharedValue([])).toBeUndefined();
  });
});

describe('condensedName', () => {
  it('shortens known component names and leaves others', () => {
    expect(condensedName('Ethernet 0')).toBe('eth0');
    expect(condensedName('Outlet 3')).toBe('O3');
    expect(condensedName('swp49')).toBe('swp49');
  });
});

describe('server row names', () => {
  const slot = { metadata: { name: 'k3m8p2x7qa' }, spec: { displayName: 'old-host.rack-01.example' } };
  const capacity = { name: 'k3m8p2x7qa', device: 'k7m2x9q4ab', deviceUID: 'uid-1' };
  const device = { metadata: { name: 'k7m2x9q4ab', uid: 'uid-1' }, spec: {} };
  it('names a server after its Device, never the planned slot it fills', () => {
    expect(serverRowLabel(capacity, device, slot)).toEqual({ label: 'k7m2x9q4ab', typed: 'k7m2x9q4ab' });
  });
  it('uses the slot name only when no Device is recorded', () => {
    expect(serverRowLabel({ name: 'k3m8p2x7qa' }, undefined, slot)).toEqual({ label: 'old-host.rack-01.example', typed: 'old-host.rack-01.example' });
  });
  it('puts the model before a bare ID, and has staff type the ID alone', () => {
    const modelled = { ...device, spec: { identity: { model: 'EX-1U-C' } } };
    expect(serverRowLabel(capacity, modelled, slot)).toEqual({ label: 'EX-1U-C · k7m2x9q4ab', typed: 'k7m2x9q4ab' });
    const named = { ...modelled, spec: { ...modelled.spec, displayName: 'Example server 01' } };
    expect(serverRowLabel(capacity, named, slot)).toEqual({ label: 'Example server 01', typed: 'Example server 01' });
    // Another incarnation of the Device is not this server.
    expect(serverRowLabel({ ...capacity, name: 'example-capacity', deviceUID: 'uid-9' }, modelled).label).toBe('example-capacity');
  });
});
