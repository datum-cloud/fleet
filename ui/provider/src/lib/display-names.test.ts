import { describe, expect, it } from 'vitest';
import { capacityLabel, condensedName, displayLabel, humanName, recordedName, sharedValue, withoutContext, withoutLeadingContext } from './display-names';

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
});

describe('capacityLabel', () => {
  const uid = '0a1b2c3d-0000-4000-8000-000000000001';
  const capacity = { name: `device-${uid}`, device: 'importer-0123456789abcdef0123', deviceUID: uid };
  const device = (displayName?: string, deviceUID = uid, name = capacity.device) => ({ metadata: { name, uid: deviceUID }, spec: { displayName } });

  it('names capacity by the display name of the Device it was registered for', () => {
    expect(capacityLabel(capacity, device('Example server 01'))).toBe('Example server 01');
  });

  it('ignores another Device, a later incarnation, or a generated display name', () => {
    expect(capacityLabel(capacity, device('Example server 01', 'another-uid'))).toBe(capacity.name);
    expect(capacityLabel(capacity, device('Example server 01', uid, 'other-device'))).toBe(capacity.name);
    expect(capacityLabel(capacity, device('0123456789abcdef0123'))).toBe(capacity.name);
  });

  it('otherwise uses a human capacity name, then a human Device name, then the capacity name', () => {
    expect(capacityLabel({ name: 'example-capacity-01', device: 'example-server-01' })).toBe('example-capacity-01');
    expect(capacityLabel({ ...capacity, device: 'example-server-01' })).toBe('example-server-01');
    expect(capacityLabel(capacity)).toBe(capacity.name);
    expect(capacityLabel(capacity, device(undefined))).toBe(capacity.name);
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
