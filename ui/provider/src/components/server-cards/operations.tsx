import { Text } from '@datum-cloud/datum-ui/typography';
import { useMemo } from 'react';
import { Link, useLocation } from 'react-router';
import type { RawDevice } from '../../inventory';
import { ACTION_WORDS } from '../../lib/device-power';
import { operationOutcome, operationView, useOperations, type OperationRecord } from '../../lib/operations';
import { useSummaryClock } from '../../lib/server-status';
import { pluginBase } from '../device-usage';
import { Pill } from '../fleet-ui';
import { SiteSection } from '../site-page';
import { cardId, CardTable, or, W, type CardScope } from './shared';

const detailOf = (record: OperationRecord) => operationOutcome(record)?.detail ?? record.message ?? record.reason ?? record.why;
const when = (value?: string) => value ? value.slice(0, 16).replace('T', ' ') : undefined;

/** The newest operations on this Device. `hideEmpty` leaves the card out once the read finds none. */
export function OperationsCard({ device, scope = 'server', hideEmpty = false }: { device: RawDevice; scope?: CardScope; hideEmpty?: boolean }) {
  const O = W.operations;
  const read = useOperations(true);
  const now = useSummaryClock();
  const base = pluginBase(useLocation().pathname);
  const records = useMemo(() => (read.data?.records ?? [])
    .filter(record => record.device === device.metadata.name)
    .sort((a, b) => (b.createdAt ?? '').localeCompare(a.createdAt ?? ''))
    .slice(0, 5), [read.data, device.metadata.name]);
  const name = (record: OperationRecord) => {
    const view = operationView(record, now);
    return record.action ? `${view.kindLabel} · ${ACTION_WORDS[record.action] ?? record.action}` : view.kindLabel;
  };
  if (hideEmpty && read.data && !read.data.unreadable.length && records.length === 0) return null;
  return <SiteSection id={cardId(scope, 'operations')} title={O.title} count={read.data ? records.length : undefined} testId={`fleet-plugin-${scope}-operations`}
    aside={<Link to={`${base}/operations`} className="fleet-link text-sm">{O.all}</Link>}>
    {read.data?.unreadable.length ? <Text as="p" size="xs" textColor="muted" className="border-b px-4 py-2">{O.unreadable(read.data.unreadable.join(', '))}</Text> : null}
    {read.isLoading ? <Text as="p" size="sm" textColor="muted" className="px-4 py-3" aria-busy="true">…</Text>
      : read.error && !read.data ? <Text as="p" size="sm" textColor="muted" className="px-4 py-3">{O.unreadable(O.title)}</Text>
        : records.length === 0 ? <Text as="p" size="sm" textColor="muted" className="px-4 py-3">{O.none}</Text>
          : <CardTable label={O.title} rows={records} rowKey={record => `${record.kind}/${record.name}`} columns={[
            { head: O.operation, cell: record => <span className="font-medium">{name(record)}</span> },
            { head: O.result, cell: record => { const result = operationOutcome(record); return <Pill tone={result?.tone ?? (record.phase ? 'info' : 'unknown')}>{result?.label ?? record.phase ?? O.running}</Pill>; } },
            { head: O.started, cell: record => <span className="tabular-nums">{or(when(record.admittedAt ?? record.createdAt))}</span> },
            { head: O.finished, cell: record => <span className="tabular-nums">{or(when(record.finishedAt))}</span> },
            { head: O.detail, cell: record => <span className="block min-w-64 whitespace-normal break-words" title={detailOf(record)}>{detailOf(record) ?? ''}</span>, empty: record => !detailOf(record) },
          ]} />}
  </SiteSection>;
}
