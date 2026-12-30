// Long-running operations on the staff pages (proposal slice P4): the line a
// server's row and its Server page show, and Servers › Operations. Each reads
// an operation through operationView (lib/operations.ts), so the phase and
// the elapsed time agree everywhere.

import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { Button } from '@datum-cloud/datum-ui/button';
import { DataTable, type DataTableFeatures } from '@datum-cloud/datum-ui/data-table';
import { Label } from '@datum-cloud/datum-ui/label';
import { Text } from '@datum-cloud/datum-ui/typography';
import type { ColumnDef } from '@tanstack/react-table';
import { useCallback, useMemo, type ReactNode } from 'react';
import { Link, useSearchParams } from 'react-router';
import { OPERATIONS_WORDS as W } from '../../../shared/wording';
import { actionWord, countStates } from '../lib/bulk';
import { ACTION_WORDS } from '../lib/device-power';
import { useSummaryClock } from '../lib/server-status';
import { OPERATION_KINDS, isRunning, operationOutcome, operationView, recentOperations, type OperationKind, type OperationRecord, type OperationsRead } from '../lib/operations';
import { useBulkRun } from './bulk-actions';
import { FieldSelect } from './field-select';
import { Panel, Pill, type Tone } from './fleet-ui';
import { ScrollFrame } from './scroll-fade';
import { StaffWhen } from './staff-when';

const TIMING_TONE: Record<'slow' | 'stalled' | 'overdue', Tone> = { slow: 'info', stalled: 'attention', overdue: 'attention' };

/**
 * One operation as a line: "Qualifying · Sent to the site · 2 h 10 min",
 * then "Taking longer than expected", "No report for 12 min" or "Needs action"
 * when it applies, with the reason in the pill's tooltip and a running
 * wipe's step times in the line's.
 */
export function OperationLine({ record, now, compact = false }: { record: OperationRecord; now: number; compact?: boolean }) {
  const view = operationView(record, now);
  return (
    <span className="inline-flex flex-wrap items-center gap-1" data-testid="fleet-plugin-operation-line" data-kind={record.kind} data-timing={view.timing} title={view.timingHint}>
      <span title={view.stepHint}><Text size="sm" textColor={compact ? 'muted' : undefined}>{view.line}</Text></span>
      {view.timingLabel && <Pill tone={TIMING_TONE[view.timing as 'slow' | 'stalled' | 'overdue']} testId="fleet-plugin-operation-timing">{view.timingLabel}</Pill>}
    </span>
  );
}

/** The Operation cell of a Servers row: its running operation's line, on the page's one clock. */
export function OperationCell({ record, now, fallback }: { record?: OperationRecord; now: number; fallback: string }) {
  return record ? <OperationLine record={record} now={now} compact /> : <Text size="sm" textColor="muted">{fallback}</Text>;
}

/** What the Operations tab needs to know about the servers: a label, a link and a facility for each Device. */
export interface OperationServer { label: string; href?: string; facility?: { key: string; label: string } }

interface Row { record: OperationRecord; server?: OperationServer }

/** A typed cell: the column's renderer for one row. */
const cell = (render: (row: Row) => ReactNode) => ({ row }: { row: { original: Row } }) => render(row.original);

const FILTERS = { kind: 'op_kind', facility: 'op_facility', request: 'op_request', server: 'op_server' } as const;

/**
 * Servers › Operations: every running operation and every one that ended in
 * the last day, newest first, filtered by kind, facility and request ID. A
 * server filter (the Server page's All operations and its banner's Open
 * detail) lists every operation of that one Device, however old. A
 * bulk batch running in this tab is one group above them (D15 A); its power
 * operations carry its request ID, so the request filter shows them.
 */
export function OperationsTab({ read, serverOf, allServersHref }: { read: OperationsRead | undefined; serverOf: (device: string) => OperationServer | undefined; allServersHref: string }) {
  const [params, setParams] = useSearchParams();
  const now = useSummaryClock();
  const bulk = useBulkRun(() => {});
  const kind = params.get(FILTERS.kind) ?? '';
  const facility = params.get(FILTERS.facility) ?? '';
  const request = params.get(FILTERS.request) ?? '';
  const server = params.get(FILTERS.server) ?? '';
  const setFilter = useCallback((key: keyof typeof FILTERS, value: string) => setParams((previous) => { const next = new URLSearchParams(previous); if (value) next.set(FILTERS[key], value); else next.delete(FILTERS[key]); return next; }, { replace: true }), [setParams]);

  const rows = useMemo<Row[]>(() => (!read ? [] : server ? recentOperations(read.records.filter((record) => record.device === server), now, Infinity) : recentOperations(read.records, now)).map((record) => ({ record, server: serverOf(record.device) })), [read, now, serverOf, server]);
  const shown = rows.filter((row) => (!kind || row.record.kind === kind) && (!facility || row.server?.facility?.key === facility) && (!request || row.record.requestId === request));
  const facilities = [...new Map(rows.flatMap((row) => row.server?.facility ? [[row.server.facility.key, row.server.facility.label] as const] : [])).entries()].sort((a, b) => a[1].localeCompare(b[1]));
  const requests = [...new Set([...rows.flatMap((row) => row.record.requestId ? [row.record.requestId] : []), ...(bulk.batch ? [bulk.batch.requestId] : [])])].sort();
  const running = rows.filter((row) => isRunning(row.record)).length;

  const columns = useMemo<ColumnDef<DataTableFeatures, Row, unknown>[]>(() => [
    { id: 'server', size: 180, header: W.columns.server, cell: cell((r) => r.server?.href ? <Link className="fleet-link" to={r.server.href}>{r.server.label}</Link> : <Text size="sm">{r.server?.label ?? r.record.device}</Text>) },
    // A power operation's action is the tooltip: the line is the one every page shows, and custody does not record the action.
    { id: 'operation', size: 340, header: W.columns.operation, cell: cell((r) => <span title={r.record.action ? ACTION_WORDS[r.record.action] : undefined}><OperationLine record={r.record} now={now} /></span>) },
    { id: 'outcome', size: 110, header: W.columns.outcome, cell: cell((r) => { const outcome = operationOutcome(r.record); return outcome ? <span title={r.record.qualification ? outcome.detail : [r.record.reason, r.record.message].filter(Boolean).join(': ') || undefined}><Pill tone={outcome.tone}>{outcome.label}</Pill>{r.record.qualification && outcome.detail && <Text as="span" size="xs" textColor="muted" className="block min-w-56 max-w-64 whitespace-normal">{outcome.detail}</Text>}</span> : <Text size="sm" textColor="muted">{W.blank}</Text>; }) },
    { id: 'started', size: 150, header: W.columns.started, cell: cell((r) => <Text size="sm" textColor="muted">{stamp(r.record.admittedAt ?? r.record.createdAt, now)}</Text>) },
    { id: 'deadline', size: 150, header: W.columns.deadline, cell: cell((r) => <Text size="sm" textColor="muted">{isRunning(r.record) ? stamp(r.record.deadline, now) : W.blank}</Text>) },
    { id: 'request', size: 110, header: W.columns.request, cell: cell((r) => r.record.requestId ? <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link" onClick={() => setFilter('request', r.record.requestId!)}>{r.record.requestId}</Button> : <Text size="sm" textColor="muted">{W.blank}</Text>) },
  ], [now, setFilter]);

  const batchCounts = bulk.batch ? countStates(bulk.batch.items) : undefined;
  const sent = batchCounts ? (batchCounts.done ?? 0) + (batchCounts.failed ?? 0) + (batchCounts.unknown ?? 0) : 0;
  return (
    <div className="flex flex-col gap-3" data-testid="fleet-plugin-operations">
      {read && read.unreadable.length > 0 && <Alert variant="warning"><AlertDescription>{W.unreadable(read.unreadable.map((item) => W.kindFilter[item]).join(', '))}</AlertDescription></Alert>}
      {bulk.batch && (!request || request === bulk.batch.requestId) && (
        <Panel title={W.bulk.title} testId="fleet-plugin-operations-bulk">
          <div className="flex flex-wrap items-center gap-2">
            <Pill tone={bulk.batch.finished ? 'unknown' : 'info'}>{bulk.batch.requestId}</Pill>
            <Text size="sm" data-testid="fleet-plugin-operations-bulk-line">{W.bulk.line(actionWord(bulk.batch.action), sent, bulk.batch.items.filter((item) => item.state !== 'skipped').length, !bulk.batch.finished)}</Text>
            <Link className="fleet-link text-sm" to={allServersHref}>{W.bulk.open}</Link>
            <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link" onClick={() => setFilter('request', bulk.batch!.requestId)}>{W.bulk.filter}</Button>
          </div>
          <Text as="p" size="xs" textColor="muted" className="mt-1">{W.bulk.hint}</Text>
        </Panel>
      )}
      <div className="flex flex-wrap items-end gap-3" data-testid="fleet-plugin-operations-filters">
        <Label className="flex flex-col items-stretch gap-1">{W.filters.kind}
          <FieldSelect value={kind || 'all'} onValueChange={(value) => setFilter('kind', value === 'all' ? '' : value)} options={[{ value: 'all', label: W.filters.all }, ...OPERATION_KINDS.map((item: OperationKind) => ({ value: item, label: W.kindFilter[item] }))]} />
        </Label>
        <Label className="flex flex-col items-stretch gap-1">{W.filters.facility}
          <FieldSelect value={facility || 'all'} onValueChange={(value) => setFilter('facility', value === 'all' ? '' : value)} options={[{ value: 'all', label: W.filters.all }, ...facilities.map(([key, label]) => ({ value: key, label }))]} />
        </Label>
        <Label className="flex flex-col items-stretch gap-1">{W.filters.request}
          <FieldSelect value={request || 'all'} onValueChange={(value) => setFilter('request', value === 'all' ? '' : value)} options={[{ value: 'all', label: W.filters.all }, ...requests.map((id) => ({ value: id, label: id }))]} />
        </Label>
        {server && <span className="flex flex-col gap-1 text-sm font-medium" data-testid="fleet-plugin-operations-server">{W.filters.server}
          <span className="inline-flex h-9 items-center gap-2 font-normal">{serverOf(server)?.label ?? server}<Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link" onClick={() => setFilter('server', '')}>{W.filters.clear}</Button></span>
        </span>}
        <Text size="sm" textColor="muted" className="ml-auto" data-testid="fleet-plugin-operations-counts">{W.running(running)} · {server ? W.endedAll(rows.length - running) : W.ended(rows.length - running)}</Text>
      </div>
      <Panel flush title={W.tab} count={<Text size="xs" textColor="muted">{shown.length.toLocaleString('en-US')}</Text>} testId="fleet-plugin-operations-table">
        <DataTable.Client data={shown} columns={columns} getRowId={(row) => `${row.record.kind}/${row.record.name}`} pageSize={50} className="space-y-2">
          <ScrollFrame className="fleet-table overflow-hidden">
            <DataTable.Content emptyMessage={<Text textColor="muted">{rows.length ? W.noneMatch : server ? W.noneForServer : W.none}</Text>} density="compact" headerCellClassName="h-8 px-2" cellClassName="px-2 py-1" />
          </ScrollFrame>
          {shown.length > 50 && <DataTable.Pagination />}
        </DataTable.Client>
      </Panel>
    </div>
  );
}

/** A start or a deadline, compared down the column, so absolute and in UTC. */
function stamp(value: string | undefined, now: number) {
  return value && Number.isFinite(Date.parse(value)) ? <StaffWhen at={value} form="absolute" now={now} /> : W.blank;
}
