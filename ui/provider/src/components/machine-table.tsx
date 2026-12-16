import { Button } from '@datum-cloud/datum-ui/button';
import { FieldSelect } from './field-select';
import { ApiError } from '../lib/api';
import { readFailure } from '../lib/failure';
import { STATE_KIND_LABEL, type MachineState, type MachineStateKind, type NextStep } from '../lib/machine-state';
import { ServerStateBadge, StatePopover } from './state-popover';
import { serverBadgeLabel } from '../lib/server-status';
import { shortAge, type ServerRef } from '../lib/machines';
import type { HeldServer, ProjectRow } from '../lib/project-rows';
import { capacityHref, deviceHref, machineHref, machinesHref, offeringHref, profilesHref, projectHref, projectMachineHref, unregisteredServersHref } from '../lib/links';
import { INVENTORY_NAMESPACE } from '../lib/inventory-namespace';
import { DataTable, useDataTableSearch, type DataTableFeatures } from '@datum-cloud/datum-ui/data-table';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { Text } from '@datum-cloud/datum-ui/typography';
import type { ColumnDef } from '@tanstack/react-table';
import { createContext, useContext, useMemo, type ReactNode } from 'react';
import { ScrollFrame } from './scroll-fade';
import { Link, useNavigate, useParams, useSearchParams } from 'react-router';
import { ChevronRight } from 'lucide-react';
import './machines.css';

type MachineColumn = ColumnDef<DataTableFeatures, ProjectRow, unknown>;
/** The state filter's value for a project whose Machines could not be read. */
export const UNREADABLE = 'Unreadable';

export function usePluginBase(): string {
  const { slug } = useParams();
  return `/plugins/${slug}`;
}

/**
 * True inside the project-scoped pages, on a customer project's own page:
 * Machine links stay there, and nothing offers another project. Links to a
 * server, pool or offering still go to the Bare Metal section.
 */
export const ProjectScope = createContext(false);

export type MachineHref = (project: string, namespace: string, name: string) => string;

/** Where a Machine opens: on its project's own page inside the project scope, else the Machines tab. */
export function useMachineHref(): MachineHref {
  const base = usePluginBase();
  const scoped = useContext(ProjectScope);
  return useMemo(
    () => (scoped ? (project, namespace, name) => projectMachineHref(base, project, namespace, name) : (project, namespace, name) => machineHref(base, project, namespace, name)),
    [base, scoped]
  );
}

function Muted({ children }: { children: React.ReactNode }) {
  return <Text textColor="muted">{children}</Text>;
}

/** The raw lines a tooltip lists, one per line. */
export function TipLines({ lines }: { lines: string[] }) {
  return <span className="fleet-machines-tip">{lines.map((line, i) => <span key={i}>{line}</span>)}</span>;
}

/** Where a Machine's next step is done. */
export function nextHref(base: string, next: NextStep): string {
  switch (next.to) {
    case 'offerings': return offeringHref(base, next.offering);
    case 'profiles': return profilesHref(base);
    case 'capacity': return capacityHref(base, next.pool);
    case 'register': return unregisteredServersHref(base);
    case 'device': return deviceHref(base, INVENTORY_NAMESPACE, next.name);
  }
}

/**
 * The state in staff words, without the server the view shows beside it, and
 * the customer's word from the shared wording table when it differs. It opens
 * the reason in a sentence, the customer's word, the next step as a link, and
 * the raw conditions last.
 */
export function MachineStateText({ state }: { state: MachineState }) {
  const base = usePluginBase();
  // "Waiting for capacity · 0 free of 2" already leads with the customer's word.
  const differs = state.short !== state.customer && !state.short.startsWith(`${state.customer} · `);
  return (
    <StatePopover
      label={differs ? <>{state.short} <Text as="span" textColor="muted">(customer sees {state.customer})</Text></> : state.short}
      labelText={differs ? `${state.short} (customer sees ${state.customer})` : state.short}
      extra={<Text as="p" textColor="muted">Customer sees: {state.customer}</Text>}
      attention={state.attention}
      reason={state.reason}
      next={state.next ? { text: state.next.text, to: nextHref(base, state.next) } : undefined}
      detail={state.conditions.length ? state.conditions : ['No conditions reported']}
      testId="fleet-plugin-machine-state"
      data={{ kind: state.kind, customer: state.customer }}
    />
  );
}

export function UnreadableText({ error }: { error: { status: number } }) {
  const { reason } = readFailure(new ApiError(error.status, ''));
  return (
    <StatePopover
      label="Unreadable"
      attention="unavailable"
      reason={`This project's Machines could not be read: ${reason}.`}
      testId="fleet-plugin-machine-state"
      data={{ kind: UNREADABLE }}
    />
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

function matchesSearch(row: ProjectRow, search: string): boolean {
  const needle = search.trim().toLowerCase();
  if (!needle) return true;
  return [row.name, row.namespace, row.project, row.projectLabel, row.state?.label ?? (row.held?.state && serverBadgeLabel(row.held.state)), row.server?.label, row.server?.device]
    .filter(Boolean)
    .join(' ')
    .toLowerCase()
    .includes(needle);
}

/** What a held server offers in a project's list: Deliver a machine or Open to project. */
export type HeldAction = (held: HeldServer) => ReactNode;
/** A row's server menu, beside its server, or nothing. */
export type ServerMenuOf = (row: ProjectRow) => ReactNode;

function MachineName({ project, namespace, name, href }: { project: string; namespace: string; name: string; href: MachineHref }) {
  return (
    <Tooltip message={`${namespace}/${name}`} hidden={namespace === 'default'}>
      <Link className="fleet-link" to={href(project, namespace, name)} data-testid="fleet-plugin-machine-link">{name}</Link>
    </Tooltip>
  );
}

function columns(base: string, showProject: boolean, href: MachineHref, action?: HeldAction, menu?: ServerMenuOf): MachineColumn[] {
  const all: (MachineColumn | false)[] = [
    {
      id: 'name',
      // A server without a Machine sorts by the server's name, which its Machine would take.
      accessorFn: (row) => row.name ?? row.server?.label ?? '',
      header: 'Machine',
      cell: ({ row: { original: row } }) => {
        if (row.name) return <MachineName project={row.project} namespace={row.namespace!} name={row.name} href={href} />;
        // An allocation names the server's Machine, which the project's read does not show.
        if (row.held?.machine) return <MachineName project={row.project} namespace={row.held.machine.namespace} name={row.held.machine.name} href={href} />;
        return (row.held && action?.(row.held)) || <Muted>—</Muted>;
      },
    },
    {
      id: 'state',
      accessorFn: (row) => row.state?.short ?? (row.held?.state && serverBadgeLabel(row.held.state)) ?? UNREADABLE,
      header: 'State',
      cell: ({ row: { original: row } }) =>
        row.unreadable ? <UnreadableText error={row.unreadable} />
          : row.state ? <MachineStateText state={row.state} />
            : row.held?.state ? <ServerStateBadge state={row.held.state} />
              : <Muted>—</Muted>,
    },
    showProject && {
      id: 'project',
      accessorFn: (row) => row.projectLabel,
      header: 'Project',
      cell: ({ row: { original: row } }) => <ProjectLink project={row.project} label={row.projectLabel} base={base} />,
    },
    {
      id: 'server',
      header: 'Server',
      cell: ({ row: { original: row } }) => {
        if (!row.server) return <Muted>—</Muted>;
        // With its Machine beside it, a held server's Open to project sits with the server; its menu ends the cell.
        const extra = row.name && row.held && action?.(row.held);
        const actions = menu?.(row);
        if (!extra && !actions) return <ServerLink server={row.server} base={base} />;
        return <span className="fleet-name-cell"><span><ServerLink server={row.server} base={base} />{extra}</span>{actions}</span>;
      },
    },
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

/** A Machine whose server the provider took back: it never binds again, and stays in the project until its owner deletes it. */
const isTakenBack = (row: ProjectRow): boolean => row.state?.kind === 'Reclaimed';

/**
 * The Machines taken back, after the table and closed: one summary row with
 * their count that opens their own table. They follow the table's search; a
 * state filter lists them in the table itself instead.
 */
function TakenBack({ shown, open, columns, defaultSort, frameClass }: { shown: ProjectRow[]; open: boolean; columns: MachineColumn[]; defaultSort: { id: string; desc: boolean }[]; frameClass: string }) {
  if (!shown.length) return null;
  return (
    // Open when nothing else is listed; remounted when that changes, so a click keeps it as the person left it otherwise.
    <details key={open ? 'open' : 'closed'} open={open || undefined} className="fleet-machines-disclosure fleet-taken-back" data-testid="fleet-plugin-machine-taken-back">
      <summary><ChevronRight size={14} aria-hidden="true" />Taken back ({shown.length})</summary>
      <DataTable.Client data={shown} columns={columns} getRowId={(row) => row.key} defaultSort={defaultSort}>
        <ScrollFrame className={frameClass} data-testid="fleet-plugin-machine-taken-back-table">
          <DataTable.Content />
        </ScrollFrame>
      </DataTable.Client>
    </details>
  );
}

/**
 * The table and, after it, the Machines taken back, both narrowed by the
 * table's search. When the search leaves only Machines taken back, the table
 * is hidden (no "No Machines" above them) and their row is open.
 */
function Tables({ active, takenBack, columns, defaultSort, frameClass, children: emptyMessage }: { active: ProjectRow[]; takenBack: ProjectRow[]; columns: MachineColumn[]; defaultSort: { id: string; desc: boolean }[]; frameClass: string; children: ReactNode }) {
  const { search } = useDataTableSearch();
  const taken = useMemo(() => takenBack.filter((row) => matchesSearch(row, search)), [takenBack, search]);
  const onlyTaken = taken.length > 0 && !active.some((row) => matchesSearch(row, search));
  return (
    <>
      {/* On a phone the first three columns fill the frame and the rest scroll sideways inside it. */}
      <ScrollFrame className={frameClass} hidden={onlyTaken} data-testid="fleet-plugin-machine-table">
        <DataTable.Content emptyMessage={onlyTaken ? null : emptyMessage} />
      </ScrollFrame>
      <TakenBack shown={taken} open={onlyTaken} columns={columns} defaultSort={defaultSort} frameClass={frameClass} />
    </>
  );
}

/** The state filter's prefix for a server without a Machine, before its capacity state's label. */
const SERVER_STATE = 'server:';

export function stateKey(row: ProjectRow): string {
  if (row.unreadable) return UNREADABLE;
  if (row.state) return row.state.kind;
  return row.held?.state ? `${SERVER_STATE}${serverBadgeLabel(row.held.state)}` : '';
}

/**
 * Every Machine of the rows given, searchable by Machine, server, project and
 * organization, and filterable by project and state. The project filter
 * opens the project's view; the state filter is kept in the URL. A
 * project's rows also carry its held servers, with `action` for those
 * without a Machine.
 */
export function MachineTable({ rows, projects, project, projectLabel, action, menu }: { rows: ProjectRow[]; projects: string[]; project?: string; projectLabel: (name: string) => string; action?: HeldAction; menu?: ServerMenuOf }) {
  const base = usePluginBase();
  const href = useMachineHref();
  const scoped = useContext(ProjectScope);
  const navigate = useNavigate();
  const [params, setParams] = useSearchParams();
  const state = params.get('state') ?? '';
  // With a state filter the table lists exactly that state; otherwise Machines taken back sit closed after it.
  const shown = useMemo(() => (state ? rows.filter((row) => stateKey(row) === state) : rows.filter((row) => !isTakenBack(row))), [rows, state]);
  const takenBack = useMemo(() => (state ? [] : rows.filter(isTakenBack)), [rows, state]);
  const defaultSort = useMemo(() => [{ id: project ? 'name' : 'project', desc: false }], [project]);
  const frameClass = 'fleet-table fleet-phone-columns overflow-hidden rounded-lg border';
  const definitions = useMemo(() => columns(base, !project, href, action, menu), [base, project, href, action, menu]);
  const kinds = useMemo(() => [...new Set(rows.map(stateKey))].filter(Boolean).sort(), [rows]);
  const label = (kind: string): string | undefined => (kind === UNREADABLE ? UNREADABLE : kind.startsWith(SERVER_STATE) ? kind.slice(SERVER_STATE.length) : STATE_KIND_LABEL[kind as MachineStateKind]);
  // Server states sit in their own group, so a label both kinds use reads apart.
  const choices = [...kinds, ...(state && !kinds.includes(state) ? [state] : [])];
  const option = (kind: string) => ({ value: kind, label: label(kind) ?? kind });
  const clearState = () => setParams((current) => { const next = new URLSearchParams(current); next.delete('state'); return next; });
  const projectOptions = useMemo(
    () => projects.map((name) => ({ value: name, label: projectLabel(name) })).sort((a, b) => a.label.localeCompare(b.label)),
    [projects, projectLabel]
  );

  return (
    <DataTable.Client data={shown} columns={definitions} getRowId={(row) => row.key} defaultSort={defaultSort} searchFn={matchesSearch} className="space-y-4">
      <div className="fleet-machines-toolbar">
        <DataTable.Search placeholder={scoped ? 'Search Machines' : 'Search Machines, projects, organizations'} className="w-full sm:max-w-xs" />
        {!scoped && <FieldSelect
          aria-label="Project"
          value={project ?? ''}
          none="All projects"
          options={projectOptions}
          onValueChange={(value) => navigate(value ? projectHref(base, value) : machinesHref(base))}
        />}
        <FieldSelect
          aria-label="State"
          value={state}
          none="All states"
          options={choices.filter((kind) => !kind.startsWith(SERVER_STATE)).map(option)}
          groups={[{ label: 'Servers', options: choices.filter((kind) => kind.startsWith(SERVER_STATE)).map(option) }]}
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
      <Tables active={shown} takenBack={takenBack} columns={definitions} defaultSort={defaultSort} frameClass={frameClass}>
        {state ? (
              <div className="flex flex-col items-center gap-2 py-8" data-testid="fleet-plugin-machine-no-match">
                <Text as="p" textColor="muted">No {state.startsWith(SERVER_STATE) ? 'servers' : 'Machines'} are {(label(state) ?? state).toLowerCase()}.</Text>
                <Button type="secondary" theme="outline" size="small" htmlType="button" onClick={clearState}>Clear filter</Button>
              </div>
            ) : (
              <Text as="p" textColor="muted" className="py-8 text-center">No Machines</Text>
            )}
      </Tables>
    </DataTable.Client>
  );
}
