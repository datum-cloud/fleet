import { describe, expect, it } from 'vitest';
import { toRawMachine } from './api';

describe('toRawMachine', () => {
  it('leaves power unmanaged, so Fleet never forces a freshly installed server off', () => {
    const raw = toRawMachine({ name: 'web-2', machineClass: 'standard-metal', machineProfile: 'general-purpose-24c-128g', location: 'us-central-1' });
    expect(raw.spec).not.toHaveProperty('powerState');
    expect(raw.spec.locationRef).toEqual({ name: 'us-central-1' });
  });
});
