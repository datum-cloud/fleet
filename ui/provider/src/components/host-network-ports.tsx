// The network ports a server's own operating system reported, under the BMC's
// view of them. See "Host hardware reports" in
// docs/operations/physical-inventory.md.
import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { Text } from '@datum-cloud/datum-ui/typography';
import type { Device, HostNetworkPort } from '../../../shared/fleet-api';
import { readFailure } from '../lib/device-capacity';
import { speedWords } from '../lib/device-discovery';
import { reportMismatch, SOURCE_WORDS, useHostReport } from '../lib/host-report';
import { formatAge } from '../lib/telemetry';
import { SmallTable } from './inventory-record-layout';
import { ErrorState, RestrictedState } from './states';

const unknown = <Text textColor="muted">Unknown</Text>;
const numeric = (value?: string) => value ? <span className="inventory-numeric">{value}</span> : unknown;

function portRow(port: HostNetworkPort) {
  const id = port.vendorID && port.deviceID ? `${port.vendorID}:${port.deviceID}` : undefined;
  return [
    port.name,
    numeric(port.macAddress),
    port.model ?? unknown,
    numeric(port.pciAddress),
    numeric(id),
    port.driver ?? unknown,
    numeric(port.firmware),
    numeric(speedWords(port.speedMbps)),
    port.linkUp === undefined ? unknown : port.linkUp ? 'Up' : 'Down',
  ];
}

/** A report's time is its writer's clock, so one ahead of this clock is said to be. */
function observedWords(observedAt: string) {
  const age = (Date.now() - Date.parse(observedAt)) / 1000;
  if (!Number.isFinite(age)) return 'at an unknown time';
  return age < -60 ? 'at a time in the future, so a clock is wrong' : formatAge(age);
}

/** Nothing without a report: most servers have none. */
export function HostNetworkPorts({ device }: { device: Device }) {
  const report = useHostReport(device);
  if (report.error) {
    const { denied, reason } = readFailure(report.error);
    return <div title={reason} data-testid="fleet-plugin-host-report-unreadable">
      {denied ? <RestrictedState message="You don't have permission to read what this server reports about its network ports." />
        : <ErrorState error={new Error("This server's report of its network ports could not be read.")} onRetry={() => void report.refetch()} />}
    </div>;
  }
  if (!report.data) return null;
  const { source, observedAt, networkPorts } = report.data.spec;
  const mismatch = reportMismatch(device, report.data);
  return <div>
    <h5>Network ports · reported by the {SOURCE_WORDS[source] ?? source}, <time dateTime={observedAt} title={observedAt}>{observedWords(observedAt)}</time></h5>
    {mismatch ? <Alert variant="warning"><AlertDescription>Not shown: {mismatch}</AlertDescription></Alert>
      : !networkPorts ? <Text as="p" textColor="muted">Network ports were not read</Text>
        : !networkPorts.length ? <Text as="p" textColor="muted">No network ports reported</Text>
          : <SmallTable label="Reported network ports" head={['Port', 'MAC address', 'Card', 'PCI address', 'PCI ID', 'Driver', 'Firmware', 'Speed', 'Link']} rows={networkPorts.map(portRow)} />}
  </div>;
}
