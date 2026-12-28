import { MachineStateText, MachineTable, nextHref, ProjectLink, ProjectScope, ServerLink, UnreadableText, usePluginBase } from './machine-table';
import { offersServerMenu, ServerMenu, serverRow, useServerActions } from './server-actions';
import { ScrollFrame } from './scroll-fade';
import { MakeUsable } from './make-usable';
import { ResultNote, useResult } from './result-note';
import { StatePopover } from './state-popover';
import { ErrorOrRestrictedState, LoadingState } from './states';
import { capacityHref, machinesHref, offeringHref, projectMachinesHref } from '../lib/links';
import { conditionLabel, MACHINE_REASON, reasonWords, type MachineState, type NextStep } from '../lib/machine-state';
import { readFailure } from '../lib/failure';
import { shortAge, type MachineRow, type MachinesView } from '../lib/machines';
import { projectRows, type HeldServer, type ProjectRow } from '../lib/project-rows';
import type { MachineCapacity } from '../types';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@datum-cloud/datum-ui/table';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { Text } from '@datum-cloud/datum-ui/typography';
import { Button } from '@datum-cloud/datum-ui/button';
import { useCallback, useContext, useMemo, type ReactNode } from 'react';
import { ChevronRight, RefreshCw, SquareArrowOutUpRight } from 'lucide-react';
import { Link } from 'react-router';
import './machines.css';

function Fact({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div>
      <dt>{label}</dt>
      <dd>{children}</dd>
    </div>
  );
}

function Crumbs({ children }: { children: ReactNode[] }) {
  return (
    <nav aria-label="Breadcrumb" className="fleet-machines-crumbs">
      <ol>{children.map((child, i) => <li key={i}>{child}</li>)}</ol>
    </nav>
  );
}

function NextLink({ next, base }: { next: NextStep; base: string }) {
  const to = nextHref(base, next);
  return <Link className="fleet-link fleet-machines-next" to={to} data-testid="fleet-plugin-machine-next">{next.text}</Link>;
}

function When({ iso }: { iso?: string }) {
  if (!iso) return <>—</>;
  return <Tooltip message={iso}><span>{shortAge(iso)} ago</span></Tooltip>;
}

/** The capacity a server stands for, linked to its pool on the Servers page. */
function CapacityLink({ capacity, name, base }: { capacity?: MachineCapacity; name: string; base: string }) {
  if (!capacity) return <span>{name}</span>;
  return (
    <Tooltip message={`${capacity.namespace ?? ''}/${capacity.name}`}>
      <Link className="fleet-link" to={capacityHref(base, capacity.pool)}>{capacity.pool ?? capacity.name}</Link>
    </Tooltip>
  );
}

function Power({ row }: { row: MachineRow }) {
  const observed = row.machine?.status?.power?.state;
  if (!observed) return null;
  const intent = row.machine?.spec.powerState;
  const differs = intent !== undefined && intent !== observed;
  const at = row.powerObservedAt;
  const seen = at ? `read from the server's BMC ${shortAge(at)} ago` : undefined;
  const reason = differs
    ? `${observed}, ${seen ?? 'time not reported'}; ${intent} requested.`
    : at ? `Read from the server's BMC ${shortAge(at)} ago.` : observed === 'Unknown' ? 'Fleet cannot tell the power state now.' : 'Proven by the last power operation on the server; time not reported.';
  return (
    <Fact label="Power">
      <StatePopover
        label={<>{observed}{differs && <span className="fleet-state" data-attention="unavailable"> → {intent}</span>}{at && <span className="fleet-muted"> · {shortAge(at)} ago</span>}</>}
        labelText={differs ? `${observed}, requested ${intent}` : observed}
        reason={reason}
        detail={at ? [at] : undefined}
        testId="fleet-plugin-machine-power"
      />
    </Fact>
  );
}

// Reasons that say a profile is not there yet; when Fleet's own reads show it does not exist at all, they say so.
const PROFILE_PENDING = new Set(['MachineProfilePending', 'SourceMachineProfilePending', 'ProfileNotFound']);

/** A condition's reason in plain words, agreeing with the Machine's state. */
export function conditionWords(c: { reason?: string; message?: string }, state?: Pick<MachineState, 'kind' | 'reason'>): { label: string; reason: string } {
  const reason = c.reason ?? '';
  if (state?.kind === 'ProfileMissing' && PROFILE_PENDING.has(reason)) return { label: 'Hardware profile not found', reason: state.reason };
  return MACHINE_REASON[reason] ?? { label: reasonWords(reason), reason: c.message || reasonWords(reason) };
}

// Closed by default: the offering, the allocation record and the conditions are what Fleet wrote, behind the
// state's own words. Plain names lead; the type, status and reason as Fleet wrote them are in each reason's Details.
function Conditions({ row, allocation, base }: { row: MachineRow; allocation?: string; base: string }) {
  const conditions = [...(row.machine?.status?.conditions ?? [])].sort((a, b) => (b.lastTransitionTime ?? '').localeCompare(a.lastTransitionTime ?? ''));
  return (
    <details className="fleet-machines-disclosure" data-testid="fleet-plugin-machine-details">
      <summary><ChevronRight size={14} aria-hidden="true" />Conditions</summary>
      <div className="fleet-machines-section">
      {(row.offering || allocation) && (
        <dl className="fleet-machines-facts" aria-label="Allocation">
          {row.offering && (
            <Fact label="Offering">
              <Tooltip message={row.offering} hidden={row.offering === row.offeringLabel}>
                <Link className="fleet-link" to={offeringHref(base, row.offering)} data-testid="fleet-plugin-machine-offering">{row.offeringLabel}</Link>
              </Tooltip>
            </Fact>
          )}
          {allocation && <Fact label="Allocation"><span className="font-mono text-xs" data-testid="fleet-plugin-machine-allocation">{allocation}</span></Fact>}
        </dl>
      )}
      {conditions.length === 0 ? (
        <Text as="p" textColor="muted">None reported</Text>
      ) : (
        <ScrollFrame className="fleet-machines-dense">
          <Table aria-label="Conditions" data-testid="fleet-plugin-machine-conditions">
            <TableHeader>
              <TableRow><TableHead>Condition</TableHead><TableHead>Status</TableHead><TableHead>Reason</TableHead><TableHead>Changed</TableHead></TableRow>
            </TableHeader>
            <TableBody>
              {conditions.map((c) => {
                const words = conditionWords(c, row.state);
                return (
                  <TableRow key={c.type}>
                    <TableCell>{conditionLabel(c.type)}</TableCell>
                    <TableCell><span className="fleet-machines-mark" data-status={c.status}>{c.status}</span></TableCell>
                    <TableCell>
                      {c.reason ? (
                        <StatePopover
                          label={words.label}
                          reason={words.reason}
                          detail={[`${c.type} ${c.status} · ${c.reason}${c.message && c.message !== words.reason ? `: ${c.message}` : ''}`]}
                        />
                      ) : '—'}
                    </TableCell>
                    <TableCell><When iso={c.lastTransitionTime} /></TableCell>
                  </TableRow>
                );
              })}
            </TableBody>
          </Table>
        </ScrollFrame>
      )}
      </div>
    </details>
  );
}

/** One Machine: who it belongs to, its state and what to do, its server, and its conditions. */
export function MachineDetail({ view, project, namespace, name }: { view: MachinesView; project: string; namespace: string; name: string }) {
  const base = usePluginBase();
  // On the project's own page the host shows the project, so the crumbs lead back to its Machines alone.
  const scoped = useContext(ProjectScope);
  const label = view.projectLabel(project);
  const projectRead = view.projects.find((p) => p.project === project);
  const row = view.rows.find((r) => r.project === project && r.namespace === namespace && r.name === name);
  const { result, show, clear } = useResult();
  const server = useServerActions({ show, clear, onWritten: () => refresh(view) });
  const crumbs = scoped
    ? [<Link key="m" className="fleet-link" to={projectMachinesHref(base, project)}>Machines</Link>, <span key="n">{name}</span>]
    : [<Link key="m" className="fleet-link" to={machinesHref(base)}>Machines</Link>, <ProjectLink key="p" project={project} label={label} base={base} />, <span key="n">{name}</span>];

  if (!row?.state || !row.machine) {
    return (
      <div className="flex flex-col gap-4" data-testid="fleet-plugin-machine-detail">
        <Crumbs>{crumbs}</Crumbs>
        {projectRead?.error ? (
          <p className="fleet-machines-title"><UnreadableText error={projectRead.error} /></p>
        ) : (
          <Text as="p" textColor="muted">Machine not found</Text>
        )}
      </div>
    );
  }
  const { state, machine } = row;
  const allocation = state.allocation;
  return (
    <article className="flex flex-col gap-5" data-testid="fleet-plugin-machine-detail" aria-labelledby="fleet-machine-title">
      <div className="flex flex-col gap-1">
        <Crumbs>{crumbs}</Crumbs>
        <div className="fleet-machines-title">
          <h2 id="fleet-machine-title">{name}</h2>
          <span className="fleet-machines-state"><MachineStateText state={state} /></span>
          {state.next && <NextLink next={state.next} base={base} />}
          {row.server?.capacity && offersServerMenu(row.server.capacity, project, { namespace, name, deleting: !!machine.metadata.deletionTimestamp, reclaimed: state.kind === 'Reclaimed' }) && (
            <span className="fleet-machines-menu" data-testid="fleet-plugin-machine-server-menu">
              <ServerMenu row={serverRow(row.server.capacity, view.serverState(row.server.capacity), row.server.label, view.projectLabel)} actions={server} />
            </span>
          )}
        </div>
      </div>
      <ResultNote result={result} onDismiss={clear} />
      {server.dialogs}
      <dl className="fleet-machines-facts" aria-label="Machine">
        {!scoped && <Fact label="Project"><ProjectLink project={project} label={label} base={base} /></Fact>}
        <Fact label="Hardware profile">{row.profile}</Fact>
        <Fact label="Server">{row.server ? <ServerLink server={row.server} base={base} /> : '—'}</Fact>
        {allocation && <Fact label="Pool"><CapacityLink capacity={state.capacity} name={allocation.spec.machineCapacityRef.name} base={base} /></Fact>}
        <Power row={row} />
        <Fact label="Location">{machine.spec.locationRef.name}</Fact>
        <Fact label="Created"><When iso={row.createdAt} /></Fact>
        {namespace !== 'default' && <Fact label="Namespace">{namespace}</Fact>}
      </dl>
      <Conditions row={row} allocation={allocation?.metadata.name} base={base} />
    </article>
  );
}

/** After a reservation write or a new Machine: the Machines and allocations are read again (the capacities refresh with the write). */
function refresh(view: Pick<MachinesView, 'refetch' | 'refetchAllocations'>) {
  view.refetch();
  view.refetchAllocations();
}

/** The project's Machines and held servers, one row per Machine and server pair. */
function ProjectMachineTable({ view, project }: { view: MachinesView; project: string }) {
  const rows = useMemo(() => projectRows(view, project), [view, project]);
  const { result, show, clear } = useResult();
  const label = view.projectLabel(project);
  const actions = useServerActions({ show, clear, onWritten: () => refresh(view) });
  const { startCreate, startReserve, reserveBlocked, startSetLocation } = actions;
  const action = useCallback(
    ({ server, fix, create, afterFix }: HeldServer) =>
      create ? (
        <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link fleet-create-machine" data-testid="fleet-plugin-create-machine" onClick={() => { clear(); startCreate(create); }}>
          Deliver a machine
        </Button>
      ) : fix && server.capacity ? (
        <MakeUsable fix={fix} project={label} capacity={server.capacity} onDone={show} onUsable={afterFix && (() => startCreate(afterFix, true))} />
      ) : null,
    [clear, show, label, startCreate]
  );
  // A row on a server reserved for the project, or reserved for nobody and bound to the row's own Machine, has the
  // Servers table's menu (offersServerMenu); a Machine with no server, deleted or taken back has none.
  const { projectLabel, serverState } = view;
  const menu = useCallback(
    (row: ProjectRow) => {
      const capacity = row.held?.server.capacity;
      if (!row.held || !capacity) return null;
      const machine = row.name && row.namespace
        ? { namespace: row.namespace, name: row.name, deleting: !!row.machine?.metadata.deletionTimestamp, reclaimed: row.state?.kind === 'Reclaimed' }
        : row.held.machine;
      if (!offersServerMenu(capacity, project, machine)) return null;
      return <ServerMenu row={serverRow(capacity, row.held.state ?? serverState(capacity), row.held.server.label, projectLabel, row.name ? undefined : row.held.create)} actions={{ startReserve, reserveBlocked, startCreate, startSetLocation }} />;
    },
    [project, projectLabel, serverState, startReserve, reserveBlocked, startCreate, startSetLocation]
  );
  // With nothing to list, the held servers may be missing only because the allocations are not read yet.
  if (rows.length === 0 && !view.allocations) {
    return view.allocationsError
      ? <ErrorOrRestrictedState error={view.allocationsError} restrictedMessage={readFailure(view.allocationsError).reason} onRetry={view.refetchAllocations} />
      : <LoadingState />;
  }
  return (
    <>
      <ResultNote result={result} onDismiss={clear} />
      {actions.dialogs}
      <MachineTable rows={rows} projects={view.projects.map((p) => p.project)} project={project} projectLabel={view.projectLabel} action={action} menu={menu} />
    </>
  );
}

/** One consumer project's Machines with their servers: the table is the page. */
export function ProjectView({ view, project }: { view: MachinesView; project: string }) {
  const base = usePluginBase();
  // On the project's own page the host shows the project's name and navigation.
  const scoped = useContext(ProjectScope);
  const label = view.projectLabel(project);
  const read = view.projects.find((p) => p.project === project);
  return (
    <article className="flex flex-col gap-5" data-testid="fleet-plugin-project-view" aria-labelledby={scoped ? undefined : 'fleet-project-title'} aria-label={scoped ? label : undefined}>
      {!scoped && <div className="flex flex-col gap-1">
        <Crumbs>{[<Link key="m" className="fleet-link" to={machinesHref(base)}>Machines</Link>, <span key="p">{label}</span>]}</Crumbs>
        <div className="fleet-machines-title">
          <Tooltip message={project} hidden={label === project}>
            <h2 id="fleet-project-title">{label}</h2>
          </Tooltip>
          <Tooltip message="Project page">
            <Link className="fleet-machines-portal" to={projectMachinesHref(base, project)} aria-label={`Project page for ${label}`} data-testid="fleet-plugin-project-portal">
              <SquareArrowOutUpRight size={14} aria-hidden="true" />
            </Link>
          </Tooltip>
          {!read && view.projects.length > 0 && (
            <Tooltip message="No active Bare Metal ServiceConsumer for this project"><span className="fleet-state" data-attention="unavailable">Machines not enabled</span></Tooltip>
          )}
        </div>
      </div>}
      <ProjectMachineTable view={view} project={project} />
    </article>
  );
}

/** The Machines pages' header actions: "Not current" after a failed refresh, and Refresh. */
export function MachinesRefresh({ view }: { view: Pick<MachinesView, 'stale' | 'refetch'> }) {
  return (
    <>
      {view.stale && (
        <StatePopover
          label="Not current"
          attention="unavailable"
          reason={`The last refresh failed: ${readFailure(view.stale.error).reason}. Showing Machines as read ${shortAge(new Date(view.stale.since).toISOString())} ago.`}
          testId="fleet-plugin-stale"
        />
      )}
      <Button type="secondary" theme="borderless" size="icon" htmlType="button" aria-label="Refresh" onClick={view.refetch} icon={<RefreshCw size={16} aria-hidden="true" />} />
    </>
  );
}
