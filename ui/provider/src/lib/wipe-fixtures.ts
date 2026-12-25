// Synthetic DeviceWipeRequests for fixture builds and tests. Imported lazily
// behind the fixture flag, so production bundles drop it. The free fixture
// server has one request that needed a second wipe, and one refused earlier.
import type { DeviceWipeRequest, OperationPhase, WipeRequestPhase } from '../../../shared/fleet-api';
import { FIXTURE_NAMES, inventoryFixture } from './inventory-fixtures';
import { incarnation } from './power-fixtures';

const LOADED = Date.now();
const HOUR = 3_600_000;
const at = (offsetMs: number) => new Date(LOADED + offsetMs).toISOString().replace(/\.\d{3}Z$/, 'Z');
const systemUUID = (name: string) => inventoryFixture.devices.find(device => device.metadata.name === name)!.spec.identity.systemUUID!.toLowerCase();

function request(device: string, suffix: string, created: number, reason: string, status: { phase: WipeRequestPhase; reason?: string; message?: string; accepted?: boolean; wipes?: [OperationPhase, string?][] }): DeviceWipeRequest {
  const name = `${device}-wipe-${suffix}`;
  const ended = ['Succeeded', 'Failed', 'Cancelled'].includes(status.phase);
  return {
    apiVersion: 'fleet.datumapis.com/v1alpha1', kind: 'DeviceWipeRequest',
    metadata: { name, namespace: 'default', uid: `synthetic-${name}`, creationTimestamp: at(created), labels: incarnation(device) },
    spec: { creator: { username: 'staff@example.com', uid: 'synthetic-staff@example.com' }, deviceRef: { name: device }, authority: { serviceRequest: { reason } }, expectedSystemUUID: systemUUID(device) },
    status: {
      phase: status.phase, reason: status.reason, message: status.message,
      ...(status.accepted && { acceptance: { at: at(created + 10_000), inputDigest: 'sha256:0000000000000000000000000000000000000000000000000000000000000000', fence: 4, pin: {} } }),
      ...(status.wipes && { wipes: status.wipes.map(([phase, why], index) => ({ name: `${name}-wipe-${index + 1}`, step: index + 1, fence: 4 + index, phase, ...(why && { reason: why }) })) }),
      ...(ended && { finishedAt: at(created + HOUR) }),
    },
  };
}

const server = FIXTURE_NAMES.server;

export const fixtureWipeRequests: DeviceWipeRequest[] = [
  request(server, 'k4n7s', -30 * HOUR, 'Drive moved from another customer server', { phase: 'Succeeded', accepted: true, wipes: [['Failed', 'StepFailed'], ['Succeeded']] }),
  request(server, 'b2c9d', -40 * HOUR, 'Wipe before resale', { phase: 'Failed', reason: 'NotFree', message: 'allocation example-allocation still names the server' }),
];
