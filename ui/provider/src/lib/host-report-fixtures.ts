import type { Device, DeviceHostReport } from '../../../shared/fleet-api';
import { FIXTURE_NAMES } from './inventory-fixtures';

const observedAt = new Date(Date.now() - 3 * 3_600_000).toISOString().replace(/\.\d{3}Z$/, 'Z');

/** A synthetic report for the matched server; every other Device has none. */
export function fixtureHostReport(device: Device): DeviceHostReport | null {
  if (device.metadata.name !== FIXTURE_NAMES.server) return null;
  const macs = device.status?.discovery?.inventory?.systems?.[0].networkInterfaces ?? [];
  return {
    metadata: { name: device.metadata.name, namespace: device.metadata.namespace },
    spec: {
      deviceRef: { name: device.metadata.name, uid: device.metadata.uid ?? '' },
      systemUUID: device.spec.identity.systemUUID!,
      source: 'RunningOS',
      observedAt,
      networkPorts: macs.map((nic, index) => ({
        name: `enp1s0f${index}np${index}`, macAddress: nic.macAddress!, pciAddress: `0000:01:00.${index}`, vendorID: '8086', deviceID: '159b',
        model: 'Example 25G network card', driver: 'ice', firmware: '4.80', speedMbps: 25000, linkUp: true,
      })),
    },
  };
}
