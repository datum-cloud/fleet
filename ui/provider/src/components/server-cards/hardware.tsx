import type { RawDevice } from '../../inventory';
import { comparedSystem, staleReason } from '../../lib/device-discovery';
import { useInstalledHardware } from '../device-installed-hardware';
import { SiteSection } from '../site-page';
import { CardTable, Facts, Missing, or, serverCardId, tally, W } from './shared';

const bytes = (value?: number) => !value ? undefined : value >= 1e12 ? `${(value / 1e12).toFixed(2)} TB` : `${Math.round(value / 1e9)} GB`;
const quantity = (value?: string) => value?.replace(/^(\d+(?:\.\d+)?)([KMGTP])i$/, '$1 $2iB');

/** What the server is built from, in plain words: the sale record's hardware where it reports it, else what the BMC observed, and each drive. */
export function HardwareCard({ device }: { device: RawDevice }) {
  const H = W.hardware;
  const { hardware } = useInstalledHardware(device);
  const inventory = device.status?.discovery?.inventory;
  const system = inventory && !staleReason(inventory, device) ? comparedSystem(device) : undefined;
  const cpu = hardware?.cpu;
  const processors = system?.processors;
  const cores = cpu?.cores ?? processors?.cores;
  const threads = cpu?.threads ?? processors?.threads;
  const sockets = cpu?.sockets ?? processors?.sockets;
  const facts: [string, string | undefined][] = [
    [H.cpu, [cpu?.model ?? processors?.model, cpu?.architecture].filter(Boolean).join(' · ')],
    [H.cores, [cores && H.coreCount(cores), threads && H.threadCount(threads), sockets && H.socketCount(sockets)].filter(Boolean).join(' · ')],
    [H.memory, quantity(hardware?.memory?.capacity) ?? (system?.memoryMiB ? `${Math.round(system.memoryMiB / 1024)} GiB` : undefined)],
    [H.disks, hardware?.disks?.length ? tally(hardware.disks.map(disk => [quantity(disk.capacity), disk.media, disk.interface].filter(Boolean).join(' ') || disk.name)) : undefined],
    [H.nics, hardware?.interfaces?.length ? tally(hardware.interfaces.map(nic => [nic.speed, nic.type].filter(Boolean).join(' ') || nic.name)) : undefined],
    [H.gpus, hardware?.gpus?.length ? tally(hardware.gpus.map(gpu => [gpu.vendor, gpu.model, quantity(gpu.memory)].filter(Boolean).join(' ') || gpu.name)) : undefined],
    [H.bootMode, hardware?.firmware?.bootMode],
  ];
  const drives = (system?.storage?.drives ?? []).filter(drive => !drive.absent);
  const missing = facts.filter(([, value]) => !value).map(([label]) => label);
  return <SiteSection id={serverCardId('hardware')} title={H.title} testId="fleet-plugin-server-hardware">
    {facts.some(([, value]) => value) && <Facts rows={facts.flatMap(([label, value]) => value ? [{ label, value }] : [])} />}
    <Missing text={missing.length ? H.notReported(missing.join(', ')) : undefined} />
    {drives.length > 0 && <div className="border-t">
      <CardTable label={H.drives} rows={drives} rowKey={drive => drive.id} columns={[
        { head: H.drive, cell: drive => <span className="font-medium">{drive.model ?? drive.id}</span> },
        { head: H.capacity, cell: drive => <span className="tabular-nums">{or(bytes(drive.capacityBytes))}</span>, empty: drive => !drive.capacityBytes },
        { head: H.protocol, cell: drive => or(drive.protocol), empty: drive => !drive.protocol },
        { head: H.media, cell: drive => or(drive.mediaType), empty: drive => !drive.mediaType },
        { head: H.serial, cell: drive => <span className="tabular-nums">{or(drive.serialNumber)}</span>, empty: drive => !drive.serialNumber },
      ]} />
    </div>}
  </SiteSection>;
}
