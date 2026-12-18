import type { Device, Hardware } from '../../../shared/fleet-api';
import { readFailure, useInventoryCapacities } from '../lib/device-capacity';
import { staleReason } from '../lib/device-discovery';
import { INVENTORY_NAMESPACE } from '../lib/inventory-namespace';
import { Facts, FactSection, SmallTable } from './inventory-record-layout';

function ReportedList({ label, columns, rows }: { label: string; columns: string[]; rows?: (string | number | undefined)[][] }) {
  return <div><h5>{label}{rows && ` · ${rows.length}`}</h5>
    {rows?.length ? <SmallTable label={label} head={columns} rows={rows.map(row => row.map(value => value ?? 'Not reported'))} />
      : <p className="inventory-muted">{rows ? 'None reported' : 'Not reported'}</p>}
  </div>;
}

function CapacityFacts({ hardware }: { hardware: Hardware }) {
  const { cpu, memory, firmware, gpus, disks, interfaces } = hardware;
  return <>
    <Facts items={[
      { label: 'CPU model', value: cpu?.model }, { label: 'Architecture', value: cpu?.architecture },
      { label: 'Sockets', value: cpu?.sockets }, { label: 'Total cores', value: cpu?.cores }, { label: 'Threads', value: cpu?.threads },
      { label: 'Memory capacity', value: memory?.capacity }, { label: 'Firmware boot mode', value: firmware?.bootMode },
    ].map(item => ({ ...item, always: true, empty: 'Not reported' }))} />
    <ReportedList label="GPUs" columns={['Name', 'Vendor', 'Model', 'Memory']} rows={gpus?.map(gpu => [gpu.name, gpu.vendor, gpu.model, gpu.memory])} />
    <ReportedList label="Capacity disks" columns={['Name', 'Capacity', 'Media', 'Interface']} rows={disks?.map(disk => [disk.name, disk.capacity, disk.media, disk.interface])} />
    <ReportedList label="Capacity interfaces" columns={['Name', 'Type', 'Speed']} rows={interfaces?.map(nic => [nic.name, nic.type, nic.speed])} />
  </>;
}

/**
 * The hardware the server's sale record reports, when exactly one record names
 * this Device incarnation; otherwise why it is unknown.
 */
export function useInstalledHardware(device: Device): { hardware?: Hardware; reason?: string } {
  const read = useInventoryCapacities(true);
  const matches = device.metadata.namespace === INVENTORY_NAMESPACE ? read.data?.filter(item => item.namespace === device.metadata.namespace && item.device === device.metadata.name) ?? [] : [];
  const [capacity] = matches;
  if (read.error || !read.data || matches.length !== 1 || !capacity.deviceUID || capacity.deviceUID !== device.metadata.uid) return { reason: read.error ? readFailure(read.error).reason : undefined };
  return { hardware: capacity.hardware };
}

export function InstalledHardware({ device }: { device: Device }) {
  const read = useInventoryCapacities(true);
  const matches = device.metadata.namespace === INVENTORY_NAMESPACE ? read.data?.filter(item => item.namespace === device.metadata.namespace && item.device === device.metadata.name) ?? [] : [];
  const [capacity] = matches;
  const reason = read.error ? readFailure(read.error).reason : !read.data ? 'Checking capacity inventory…'
    : !capacity ? 'No matching MachineCapacity.' : matches.length !== 1 ? 'Multiple capacities reference this device; installed hardware is unknown.'
    : !capacity.deviceUID || capacity.deviceUID !== device.metadata.uid ? 'Capacity registration does not verify this device incarnation.'
    : !capacity.hardware ? 'No hardware reported by this capacity.' : undefined;
  return <FactSection title="Installed hardware · MachineCapacity">
    {reason ? <p>{reason}</p> : <><p className="inventory-muted">Source: {capacity.name} · status.hardware</p><CapacityFacts hardware={capacity.hardware!} /></>}
  </FactSection>;
}

export function ObservedDrives({ device }: { device: Device }) {
  const inventory = device.status?.discovery?.inventory;
  const stale = staleReason(inventory, device);
  return <FactSection title="Physical drives · BMC discovery">
    {stale && <p data-tone="warning"><strong>Historical drive observation.</strong> {stale}. These drives are not verified for the current endpoint.</p>}
    {inventory && <p className="inventory-muted">Observed {inventory.observedAt} at {inventory.endpoint}</p>}
    {!inventory?.systems?.length && <p>No system storage observation available.</p>}
    {inventory?.systems?.map(system => <ReportedList key={system.id} label={`System ${system.id} drives`}
      columns={['Drive ID', 'Serial', 'Model', 'Firmware', 'Protocol', 'Media', 'Capacity (bytes)', 'Encryption status', 'RAID volume link']}
      rows={system.storage && (system.storage.drives ?? []).map(drive => [drive.id, drive.serialNumber, drive.model, drive.firmware, drive.protocol, drive.mediaType,
        drive.capacityBytes?.toLocaleString('en-US'), drive.encryptionStatus, drive.inVolume ? 'Reported' : 'Not reported'])} />)}
  </FactSection>;
}
