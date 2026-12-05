import { FieldSelect } from './field-select';
import { ApiError } from '../lib/api';
import { readFailure } from '../lib/failure';
import { STATE_KIND_LABEL, type MachineState, type MachineStateKind } from '../lib/machine-state';
import { shortAge, type MachineRow, type ServerRef } from '../lib/machines';
import { deviceHref, machineHref, machinesHref, projectHref } from '../lib/links';
import { INVENTORY_NAMESPACE } from '../lib/inventory-namespace';
import { DataTable, type DataTableFeatures } from '@datum-cloud/datum-ui/data-table';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { Text } from '@datum-cloud/datum-ui/typography';
import type { ColumnDef } from '@tanstack/react-table';
import { useMemo } from 'react';
import { Link, useNavigate, useParams, useSearchParams } from 'react-router';
import './machines.css';

type MachineColumn = ColumnDef<DataTableFeatures, MachineRow, unknown>;
/** The state filter's value for a project whose Machines could not be read. */
export const UNREADABLE = 'Unreadable';

export function usePluginBase(): string {
  const { slug } = useParams();
  return `/plugins/${slug}`;
}

function Muted({ children }: { children: React.ReactNode }) {
  return <Text textColor="muted">{children}</Text>;
}

/** The raw lines a tooltip lists, one per line. */
export function TipLines({ lines }: { lines: string[] }) {
  return <span className="fleet-machines-tip">{lines.map((line, i) => <span key={i}>{line}</span>)}</span>;
}

/** The state in staff words, without the server the view shows beside it; the raw conditions are the tooltip. */
export function MachineStateText({ state }: { state: MachineState }) {
  const raw = state.conditions.length ? state.conditions : ['No conditions reported'];
  return (
    <Tooltip message={<TipLines lines={raw} />}>
      <span className="fleet-state" data-attention={state.attention} data-kind={state.kind} aria-label={`${state.short}: ${raw.join('; ')}`} data-testid="fleet-plugin-machine-state">
        {state.short}
      </span>
    </Tooltip>
  );
}

export function UnreadableText({ error }: { error: { status: number } }) {
  const { reason } = readFailure(new ApiError(error.status, ''));
  return (
    <Tooltip message={reason}>
      <span className="fleet-state" data-attention="unavailable" aria-label={`Unreadable: ${reason}`} data-testid="fleet-plugin-machine-state">
        Unreadable
      </span>
    </Tooltip>
  );
}

/** A bound server by its label, linked to its Device record when it has one in inventory. */
export function ServerLink({ server, base }: { server: ServerRef; base: string }) {
  const identifiers = [server.capacity?.name, server.device && `Device ${server.device}`].filter((part) => part && part !== server.label).join(' · ');
  const text = server.device ? <Link className="fleet-link" to={deviceHref(base, INVENTORY_NAMESPACE, server.device)}>{server.label}</Link> : <span>{server.label}</span>;
  return <Tooltip message={identifiers} hidden={!identifiers}><span>{text}</span></Tooltip>;
}

/** A project by its "organization / project" label, linked to its view; the resource name is the tooltip. */
export function ProjectLink({ project, label, base }: { project: string; label: string; base: string }) {
  return (
    <Tooltip message={project} hidden={label === project}>
      <Link className="fleet-link" to={projectHref(base, project)}>{label}</Link>
    </Tooltip>
  );
}

function matchesSearch(row: MachineRow, search: string): boolean {
  const needle = search.trim().toLowerCase();
  if (!needle) return true;
  return [row.name, row.namespace, row.project, row.projectLabel, row.state?.label, row.server?.label, row.server?.device, row.offering, row.offeringLabel, row.profile]
    .filter(Boolean)
    .join(' ')
    .toLowerCase()
    .includes(needle);
}

function columns(base: string, showProject: boolean): MachineColumn[] {
  const all: (MachineColumn | false)[] = [
    {
      id: 'name',
      accessorFn: (row) => row.name ?? '',
      header: 'Machine',
      cell: ({ row: { original: row } }) =>
        row.name ? (
          <Tooltip message={`${row.namespace}/${row.name}`} hidden={row.namespace === 'default'}>
            <Link className="fleet-link" to={machineHref(base, row.project, row.namespace!, row.name)} data-testid="fleet-plugin-machine-link">{row.name}</Link>
          </Tooltip>
        ) : (
          <Muted>—</Muted>
        ),
    },
    showProject && {
      id: 'project',
      accessorFn: (row) => row.projectLabel,
      header: 'Project',
      cell: ({ row: { original: row } }) => <ProjectLink project={row.project} label={row.projectLabel} base={base} />,
    },
    {
      id: 'state',
      accessorFn: (row) => row.state?.short ?? UNREADABLE,
      header: 'State',
      cell: ({ row: { original: row } }) => (row.unreadable ? <UnreadableText error={row.unreadable} /> : row.state && <MachineStateText state={row.state} />),
    },
    {
      id: 'server',
      header: 'Server',
      cell: ({ row: { original: row } }) => (row.server ? <ServerLink server={row.server} base={base} /> : <Muted>—</Muted>),
    },
    {
      id: 'offering',
      header: 'Offering',
      cell: ({ row: { original: row } }) =>
        row.offering ? (
          <Tooltip message={row.offering} hidden={row.offering === row.offeringLabel}>
            <span>{row.offeringLabel}</span>
          </Tooltip>
        ) : (
          <Muted>—</Muted>
        ),
    },
    { id: 'profile', header: 'Profile', cell: ({ row: { original: row } }) => <Muted>{row.profile ?? '—'}</Muted> },
    {
      id: 'age',
      header: 'Age',
      cell: ({ row: { original: row } }) =>
        row.createdAt ? (
          <Tooltip message={row.createdAt}>
            <Muted>{shortAge(row.createdAt)}</Muted>
          </Tooltip>
        ) : (
          <Muted>—</Muted>
        ),
    },
  ];
  return all.filter((column): column is MachineColumn => !!column);
}

export function stateKey(row: MachineRow): string {
  return row.unreadable ? UNREADABLE : row.state!.kind;
}

/**
 * Every Machine of the rows given, searchable by Machine, project and
 * organization, and filterable by project and state. The project filter
 * opens the project's view; the state filter is kept in the URL.
 */
export function MachineTable({ rows, projects, project, projectLabel }: { rows: MachineRow[]; projects: string[]; project?: string; projectLabel: (name: string) => string }) {
  const base = usePluginBase();
  const navigate = useNavigate();
  const [params, setParams] = useSearchParams();
  const state = params.get('state') ?? '';
  const shown = useMemo(() => (state ? rows.filter((row) => stateKey(row) === state) : rows), [rows, state]);
  const definitions = useMemo(() => columns(base, !project), [base, project]);
  const kinds = useMemo(() => [...new Set(rows.map(stateKey))].sort(), [rows]);
  const label = (kind: string) => (kind === UNREADABLE ? UNREADABLE : STATE_KIND_LABEL[kind as MachineStateKind]);
  const projectOptions = useMemo(
    () => projects.map((name) => ({ value: name, label: projectLabel(name) })).sort((a, b) => a.label.localeCompare(b.label)),
    [projects, projectLabel]
  );

  return (
    <DataTable.Client data={shown} columns={definitions} getRowId={(row) => row.key} defaultSort={[{ id: project ? 'name' : 'project', desc: false }]} searchFn={matchesSearch} className="space-y-4">
      <div className="fleet-machines-toolbar">
        <DataTable.Search placeholder="Search Machines, projects, organizations" className="w-full sm:max-w-xs" />
        <FieldSelect
          aria-label="Project"
          value={project ?? ''}
          none="All projects"
          options={projectOptions}
          onValueChange={(value) => navigate(value ? projectHref(base, value) : machinesHref(base))}
        />
        <FieldSelect
          aria-label="State"
          value={state}
          none="All states"
          options={kinds.map((kind) => ({ value: kind, label: label(kind) }))}
          onValueChange={(value) =>
            setParams((current) => {
              const next = new URLSearchParams(current);
              if (value) next.set('state', value);
              else next.delete('state');
              return next;
            })
          }
        />
      </div>
      <div className="fleet-table overflow-hidden rounded-lg border" data-testid="fleet-plugin-machine-table">
        <DataTable.Content emptyMessage={<Text as="p" textColor="muted" className="py-8 text-center">No Machines</Text>} />
      </div>
    </DataTable.Client>
  );
}
