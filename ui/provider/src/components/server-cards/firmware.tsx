import { Text } from '@datum-cloud/datum-ui/typography';
import { SERVER_PAGE } from '../../../../shared/wording';
import type { RawDevice } from '../../inventory';
import { firmwareRows } from '../../lib/server-page';
import { useTelemetry } from '../power-telemetry';
import { SiteSection } from '../site-page';
import { blank, Facts, Missing, serverCardId, tally, W } from './shared';

/** The versions Fleet records: the BMC's and the drives', counted by version. BIOS and NIC versions are not read yet. */
export function FirmwareCard({ device }: { device: RawDevice }) {
  const F = W.firmware;
  const H = SERVER_PAGE.hardware;
  const { now } = useTelemetry();
  const rows = firmwareRows(device, now);
  const known = rows.filter(row => !blank(row.version));
  const bmc = known.filter(row => row.part.startsWith(H.bmcFirmware));
  const drives = known.filter(row => row.part.startsWith(H.drive('')));
  const missing = rows.filter(row => blank(row.version) && !row.part.startsWith(H.drive(''))).map(row => row.part);
  const facts = [
    ...bmc.map(row => ({ label: row.part === H.bmcFirmware ? F.bmc : row.part, value: <>{row.version}{row.source && <Text size="xs" textColor="muted"> · {row.source}</Text>}</> })),
    ...(drives.length ? [{ label: F.drives, value: tally(drives.map(row => row.version)) }] : []),
  ];
  return <SiteSection id={serverCardId('firmware')} title={F.title} testId="fleet-plugin-server-firmware">
    {facts.length > 0 && <Facts rows={facts} />}
    <Missing text={missing.length ? F.notRecorded(missing.join(', ')) : undefined} />
  </SiteSection>;
}
