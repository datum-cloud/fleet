import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { Device } from '../../../shared/fleet-api';
import { powerWriter } from './bulk-writers';
import * as power from './device-power';

vi.mock('./device-power', async () => ({ ...(await vi.importActual<typeof power>('./device-power')), createBulkPowerOperation: vi.fn(async () => ({})), findBulkPowerOperation: vi.fn() }));

// Synthetic records only.
const device = { metadata: { name: 'example-srv', namespace: 'default', uid: 'u-1' }, spec: { claimRef: { name: 'p' }, identity: { model: 'X' } } } as unknown as Device;
const target = { key: 'device:default/example-srv', label: 'example-srv', device };
const caller = { username: 'staff@example.com' };
beforeEach(() => vi.mocked(power.findBulkPowerOperation).mockReset());

describe('the bulk power writer', () => {
  it('settles a lost create only when the operation with the request ID is found; not found yet stays unknown, so it is never sent twice', async () => {
    const writer = powerWriter('PowerCycle', 'PDU swap', 'r-0000000a', caller);
    vi.mocked(power.findBulkPowerOperation).mockResolvedValueOnce(undefined);
    expect(await writer.applied(target)).toBeUndefined();
    vi.mocked(power.findBulkPowerOperation).mockResolvedValueOnce({} as never);
    expect(await writer.applied(target)).toBe(true);
    expect(vi.mocked(power.findBulkPowerOperation)).toHaveBeenCalledWith(device, 'r-0000000a');
  });

  it('carries the reason with the request ID, and drops only the annotation when the API refuses it', async () => {
    await powerWriter('On', 'new delivery', 'r-0000000b', caller).write(target, true);
    await powerWriter('On', 'new delivery', 'r-0000000b', caller, false).write(target, false);
    expect(vi.mocked(power.createBulkPowerOperation).mock.calls.map((call) => [call[2], call[4]])).toEqual([
      ['new delivery (request r-0000000b)', { dryRun: true, annotate: true }],
      ['new delivery (request r-0000000b)', { dryRun: false, annotate: false }],
    ]);
  });
});
