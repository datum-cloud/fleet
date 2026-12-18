// What a server's own operating system last reported about its network ports:
// the DeviceHostReport named after the Device. It is evidence for staff, not
// identity. See "Host hardware reports" in docs/operations/physical-inventory.md.
import { useQuery } from '@tanstack/react-query';
import type { Device, DeviceHostReport } from '../../../shared/fleet-api';
import { ApiError, PLUGIN_ID, PROVIDER_PROJECT, proxyFetch } from './api';
import { INVENTORY_NAMESPACE } from './inventory-namespace';
import { useInventoryRead } from './inventory-read';

const fixtures = import.meta.env.VITE_FLEET_FIXTURES === 'true';
const REPORTS = `/apis/fleet.datumapis.com/v1alpha1/namespaces/${INVENTORY_NAMESPACE}/devicehostreports`;

export const SOURCE_WORDS: Record<string, string> = { RunningOS: 'running system', BootImage: 'Fleet boot image' };

/** The Device's report, or null when there is none for this Device incarnation. */
export async function fetchHostReport(device: Device): Promise<DeviceHostReport | null> {
  if (fixtures) return (await import('./host-report-fixtures')).fixtureHostReport(device);
  try {
    const report = await proxyFetch<DeviceHostReport>(PROVIDER_PROJECT, `${REPORTS}/${encodeURIComponent(device.metadata.name)}`);
    return report && !!device.metadata.uid && report.spec.deviceRef.uid === device.metadata.uid ? report : null;
  } catch (error) {
    if (error instanceof ApiError && error.status === 404) return null;
    throw error;
  }
}

export function useHostReport(device: Device) {
  const read = useInventoryRead(() => fetchHostReport(device));
  return useQuery<DeviceHostReport | null, ApiError>({ queryKey: [PLUGIN_ID, 'host-report', device.metadata.name, device.metadata.uid], queryFn: read });
}

/** Why the report cannot be shown as this server's, or undefined when its UUID is the recorded one. */
export function reportMismatch(device: Device, report: DeviceHostReport): string | undefined {
  const recorded = device.spec.identity.systemUUID?.toLowerCase();
  if (!recorded) return 'This Device has no system UUID on record to compare the report with.';
  return recorded === report.spec.systemUUID ? undefined : `The report came from system ${report.spec.systemUUID}, not the recorded ${recorded}.`;
}
