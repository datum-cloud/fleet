import { Text } from '@datum-cloud/datum-ui/typography';
import { useQueries } from '@tanstack/react-query';
import { useMemo } from 'react';
import { Link } from 'react-router';
import type { RawDevice } from '../../inventory';
import { cidr, readDeviceAddresses } from '../../../../shared/addresses';
import { hostNics, linkState, speedWords } from '../../lib/device-discovery';
import { interfaceAddresses } from '../../lib/device-connections';
import { portTraffic, readTraffic } from '../../lib/network-traffic';
import { uplinkRows, type UplinkRow } from '../../lib/server-page';
import { FactRows, Pill } from '../fleet-ui';
import type { DetailHelpers } from '../inventory-record-detail';
import { SiteSection } from '../site-page';
import { blank, CardTable, muted, NONE, or, serverCardId, W } from './shared';

const FIXTURES = import.meta.env.VITE_FLEET_FIXTURES === 'true';

const mac = (value?: string) => (value ?? '').toLowerCase().replace(/[^0-9a-f]/g, '');

/** The switch port's traffic, one metrics read per switch. The fixture preview has no metrics. */
function useUplinkTraffic(rows: UplinkRow[] | undefined): (row: UplinkRow) => string | undefined {
  const switches = [...new Map((rows ?? []).flatMap(row => row.peerRef ? [[`${row.peerRef.namespace}/${row.peerRef.name}`, row.peerRef] as const] : [])).values()];
  const reads = useQueries({
    queries: switches.map(peer => ({
      queryKey: ['fleet-port-traffic', peer.namespace, peer.name, 10],
      queryFn: ({ signal }: { signal: AbortSignal }) => readTraffic(peer.namespace ?? 'default', peer.name, signal, 10),
      enabled: !FIXTURES,
      refetchInterval: 60_000,
      retry: false,
    })),
  });
  const now = Date.now() / 1000;
  return row => {
    if (!row.peerRef) return undefined;
    const index = switches.findIndex(peer => peer.name === row.peerRef!.name && peer.namespace === row.peerRef!.namespace);
    const series = reads[index]?.data;
    return (series && portTraffic(series, [row.peerRef.port], now)) ?? undefined;
  };
}

/**
 * The server's addresses as the provider's inventory records them: address and
 * prefix with a muted Primary mark, then the interface. Nothing when none are
 * recorded.
 */
export function AddressTable({ device, className }: { device: RawDevice; className?: string }) {
  const N = W.network;
  const addresses = readDeviceAddresses(device.spec.addresses);
  if (!addresses.length) return null;
  return <div className={className} data-testid="fleet-plugin-device-addresses"><CardTable label={N.addresses} rows={addresses} rowKey={row => cidr(row)} columns={[
    { head: N.address, cell: row => <span className="inline-flex flex-wrap items-baseline gap-x-2"><code className="break-all text-xs">{cidr(row)}</code>{row.primary && <Text size="xs" textColor="muted">{N.primary}</Text>}</span> },
    { head: N.interface, cell: row => row.interface, empty: row => !row.interface },
  ]} /></div>;
}

/**
 * Every network port in one table: its MAC, the switch port its Cable reaches,
 * and the link and speed the BMC last reported, with switch traffic when
 * metrics report it. Without recorded ports, the spec interfaces and the
 * BMC's NICs stand in.
 */
export function NetworkCard({ device, helpers }: { device: RawDevice; helpers: DetailHelpers }) {
  const N = W.network;
  const uplinks = useMemo(() => uplinkRows(device, helpers.inventory), [device, helpers.inventory]);
  const traffic = useUplinkTraffic(uplinks);
  const macs = interfaceAddresses(device).byComponent;
  const nics = hostNics(device);
  const managers = device.status?.discovery?.inventory?.managers?.flatMap(manager => manager.networkInterfaces ?? []) ?? [];
  const observed = (address?: string) => [...nics, ...managers].find(nic => address && mac(nic.macAddress) === mac(address));
  const interfaces = (device.spec.interfaces ?? []).map(item => ({ name: item.name, mac: item.macAddress, nic: observed(item.macAddress) }));
  for (const nic of nics) if (!interfaces.some(row => mac(row.mac) && mac(row.mac) === mac(nic.macAddress))) interfaces.push({ name: nic.id, mac: nic.macAddress, nic });
  const bmcNic = managers.find(nic => nic.macAddress && nic.linkStatus) ?? managers.find(nic => nic.macAddress);
  if (device.spec.bmc && bmcNic) interfaces.unshift({ name: N.bmcRow, mac: bmcNic.macAddress, nic: bmcNic });
  const count = uplinks?.length ? uplinks.length : interfaces.length;
  return <SiteSection id={serverCardId('network')} title={N.title} count={count} testId="fleet-plugin-server-network">
    <div className="border-b px-4 py-3"><FactRows rows={[{ label: N.bmcAddress, value: or(device.spec.bmc?.endpoint && <code className="break-all text-xs">{device.spec.bmc.endpoint}</code>) }]} /></div>
    <AddressTable device={device} className="border-b" />
    {!uplinks && <Text as="p" size="sm" textColor="muted" className="border-b px-4 py-2">{N.peersUnknown}</Text>}
    {uplinks?.length ? <CardTable label={N.ports} rows={uplinks} rowKey={row => row.componentID} columns={[
      { head: N.port, cell: row => <span className="font-medium">{row.port}</span> },
      { head: N.mac, cell: row => <code className="text-xs">{or(macs.get(row.componentID))}</code>, empty: row => !macs.get(row.componentID) },
      { head: N.connectedTo, cell: row => <span data-attention={row.attention} className={row.attention === 'conflict' ? 'text-destructive' : row.attention ? 'text-muted-foreground' : undefined}>{row.peerDevice ? <Link to={helpers.href('Device', row.peerDevice.namespace, row.peerDevice.name)}>{row.peer}</Link> : row.peer}</span> },
      { head: N.link, cell: row => blank(row.link) ? muted(row.link) : <Pill tone={row.link === 'Up' ? 'ok' : row.linkTone ? 'attention' : 'unknown'}>{row.link}</Pill>, empty: row => blank(row.link) },
      { head: N.speed, cell: row => muted(row.speed), empty: row => blank(row.speed) },
      { head: N.traffic, cell: row => muted(traffic(row)), empty: row => blank(traffic(row)) },
    ]} />
      : null}
    {/* The interfaces with their MACs and the link the BMC reports, when the recorded ports do not carry them. */}
    {(!uplinks?.length || !uplinks.some(row => macs.get(row.componentID))) && (interfaces.length === 0
      ? !uplinks?.length && <Text as="p" size="sm" textColor="muted" className="px-4 py-3">{N.none}</Text>
      : <div className={uplinks?.length ? 'border-t' : undefined}><CardTable label={N.interfaces} rows={interfaces} rowKey={(row, index) => `${row.name}/${row.mac ?? index}`} columns={[
          { head: N.interface, cell: row => <span className="font-medium">{row.name}</span> },
          { head: N.mac, cell: row => <code className="text-xs">{or(row.mac)}</code>, empty: row => !row.mac },
          { head: N.link, cell: row => { const link = row.nic && linkState(row.nic); return link ? <Pill tone={link.tone ? 'attention' : 'ok'}>{link.label}</Pill> : NONE; }, empty: row => !row.nic },
          { head: N.speed, cell: row => or(speedWords(row.nic?.speedMbps)), empty: row => !row.nic?.speedMbps },
        ]} /></div>)}
  </SiteSection>;
}
