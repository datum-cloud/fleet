import { SERVER_PAGE } from '../../../../shared/wording';
import type { RawDevice } from '../../inventory';
import { useServerSummary } from '../server-page';
import { Facts } from './shared';

/** The API records behind the page. */
export function RecordsFacts({ device }: { device: RawDevice }) {
  const { status, state, records } = useServerSummary(device);
  const summary = state.current ? status?.status : undefined;
  const O = SERVER_PAGE.overview;
  const sale = summary?.machineCapacityRef?.name ?? records.sale?.name;
  return <Facts rows={[
    { label: O.device, value: <code>{device.metadata.name}</code> },
    { label: O.capacity, value: sale ? <code>{sale}</code> : O.none },
    { label: O.summary, value: status ? <code>{status.metadata.name}</code> : SERVER_PAGE.noSummary },
  ]} />;
}
