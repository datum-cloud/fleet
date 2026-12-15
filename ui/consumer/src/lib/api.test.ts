import { describe, expect, it } from 'vitest';
import { toRawMachine, restartRequest } from './api';

describe('toRawMachine', () => {
  it('leaves power unmanaged, so Fleet never forces a freshly installed server off', () => {
    const raw = toRawMachine({ name: 'web-2', machineClass: 'standard-metal', machineProfile: 'general-purpose-24c-128g', location: 'us-central-1' });
    expect(raw.spec).not.toHaveProperty('powerState');
    expect(raw.spec.locationRef).toEqual({ name: 'us-central-1' });
  });
});

describe('restartRequest', () => {
  it('is a new value the Machine schema accepts for each restart', () => {
    const pattern = /^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$/;
    const first = restartRequest(Date.UTC(2026, 11, 14));
    const second = restartRequest(Date.UTC(2026, 11, 14) + 1);
    expect(first).toMatch(pattern);
    expect(first.length).toBeLessThanOrEqual(63);
    expect(second).not.toBe(first);
  });
});
