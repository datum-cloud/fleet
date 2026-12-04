import { MachineStateText, MachineTable, ProjectLink, ServerLink, UnreadableText, usePluginBase } from './machine-table';
import { CapacityStateBadge, StatusBadge } from './status-badge';
import { capacityState, type CapacityStateView } from '../lib/capacity-state';
import { capacityHref, customerProjectHref, machineHref, machinesHref } from '../lib/links';
import { applicableAssignments, type NextStep } from '../lib/machine-state';
import { shortAge, type MachineRow, type MachinesView, type ServerRef } from '../lib/machines';
import { profileRestrictionLabel } from '../lib/offerings';
import { withBinding } from '../lib/reservation';
import type { MachineCapacity } from '../types';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@datum-cloud/datum-ui/table';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { Text } from '@datum-cloud/datum-ui/typography';
import { useMemo, type ReactNode } from 'react';
import { SquareArrowOutUpRight } from 'lucide-react';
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
  const to = next.to === 'offerings' ? `${base}/offerings` : capacityHref(base, next.pool);
  return <Link className="fleet-link fleet-machines-next" to={to} data-testid="fleet-plugin-machine-next">{next.text}</Link>;
}

function When({ iso }: { iso?: string }) {
  if (!iso) return <>—</>;
  return <Tooltip message={iso}><span>{shortAge(iso)} ago</span></Tooltip>;
}

/** The capacity a server stands for, linked to its pool on the Capacity tab. */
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
  return (
    <Fact label="Power">
      <span aria-label={differs ? `${observed}, requested ${intent}` : observed}>
        {observed}
        {differs && <span className="fleet-state" data-attention="unavailable"> → {intent}</span>}
      </span>
    </Fact>
  );
}

function Conditions({ row }: { row: MachineRow }) {
  const conditions = [...(row.machine?.status?.conditions ?? [])].sort((a, b) => (b.lastTransitionTime ?? '').localeCompare(a.lastTransitionTime ?? ''));
  return (
    <section className="fleet-machines-section" aria-labelledby="fleet-machine-conditions">
      <h3 id="fleet-machine-conditions">Conditions</h3>
      {conditions.length === 0 ? (
        <Text as="p" textColor="muted">None reported</Text>
      ) : (
        <div className="fleet-machines-dense">
          <Table aria-label="Conditions" data-testid="fleet-plugin-machine-conditions">
            <TableHeader>
              <TableRow><TableHead>Condition</TableHead><TableHead>Status</TableHead><TableHead>Reason</TableHead><TableHead>Changed</TableHead></TableRow>
            </TableHeader>
            <TableBody>
              {conditions.map((c) => (
                <TableRow key={c.type}>
                  <TableCell>{c.type}</TableCell>
                  <TableCell><span className="fleet-machines-mark" data-status={c.status}>{c.status}</span></TableCell>
                  <TableCell>
                    <Tooltip message={c.message} hidden={!c.message}><span>{c.reason ?? '—'}</span></Tooltip>
                  </TableCell>
                  <TableCell><When iso={c.lastTransitionTime} /></TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </div>
      )}
    </section>
  );
}

/** One Machine: who it belongs to, its state and what to do, its server, and its conditions. */
export function MachineDetail({ view, project, namespace, name }: { view: MachinesView; project: string; namespace: string; name: string }) {
  const base = usePluginBase();
  const label = view.projectLabel(project);
  const projectRead = view.projects.find((p) => p.project === project);
  const row = view.rows.find((r) => r.project === project && r.namespace === namespace && r.name === name);
  const crumbs = [<Link key="m" className="fleet-link" to={machinesHref(base)}>Machines</Link>, <ProjectLink key="p" project={project} label={label} base={base} />, <span key="n">{name}</span>];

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
        </div>
      </div>
      <dl className="fleet-machines-facts" aria-label="Machine">
        <Fact label="Project"><ProjectLink project={project} label={label} base={base} /></Fact>
        <Fact label="Offering">
          <Tooltip message={row.offering} hidden={row.offering === row.offeringLabel}>
            <Link className="fleet-link" to={`${base}/offerings`}>{row.offeringLabel}</Link>
          </Tooltip>
        </Fact>
        <Fact label="Profile">{row.profile}</Fact>
        <Fact label="Server">{row.server ? <ServerLink server={row.server} base={base} /> : '—'}</Fact>
        {allocation && <Fact label="Capacity"><CapacityLink capacity={state.capacity} name={allocation.spec.machineCapacityRef.name} base={base} /></Fact>}
        {allocation && <Fact label="Allocation"><span className="font-mono text-xs">{allocation.metadata.name}</span></Fact>}
        <Power row={row} />
        <Fact label="Location">{machine.spec.locationRef.name}</Fact>
        <Fact label="Created"><When iso={row.createdAt} /></Fact>
        {namespace !== 'default' && <Fact label="Namespace">{namespace}</Fact>}
      </dl>
      <Conditions row={row} />
    </article>
  );
}

interface HeldServer {
  key: string;
  server: ServerRef;
  /** The Capacity tab's state, with the Machine bound to the server. */
  state?: CapacityStateView;
  machine?: { namespace: string; name: string };
}

/** The servers reserved for the project or bound to its Machines. */
function heldServers(view: MachinesView, project: string): HeldServer[] {
  const byKey = new Map<string, HeldServer>();
  const stateOf = (capacity?: MachineCapacity) => capacity && capacityState(withBinding(capacity, view.allocations), { projectLabel: view.projectLabel });
  for (const capacity of view.capacities ?? []) {
    if (capacity.reservedFor !== project) continue;
    const key = `${capacity.namespace ?? ''}/${capacity.name}`;
    byKey.set(key, { key, server: view.serverFor(capacity), state: stateOf(capacity) });
  }
  for (const allocation of view.allocations ?? []) {
    if (allocation.status?.phase === 'Released' || allocation.spec.consumerRef.name !== project) continue;
    const ref = allocation.spec.machineCapacityRef;
    const key = `${ref.namespace}/${ref.name}`;
    const capacity = view.capacities?.find((c) => c.name === ref.name && c.namespace === ref.namespace);
    const existing = byKey.get(key);
    byKey.set(key, { key, server: existing?.server ?? view.serverFor(capacity, allocation), state: existing?.state ?? stateOf(capacity), machine: allocation.spec.machineRef });
  }
  return [...byKey.values()].sort((a, b) => a.server.label.localeCompare(b.server.label));
}

function ProjectOfferings({ view, project }: { view: MachinesView; project: string }) {
  const rows = useMemo(() => {
    const offerings = new Map((view.offerings ?? []).map((o) => [o.name, o]));
    const names = [...new Set((view.assignments ?? []).map((a) => a.offering))];
    return names
      .flatMap((name) => applicableAssignments(view.assignments ?? [], name, project).map((assignment) => ({ assignment, offering: offerings.get(name) })))
      .sort((a, b) => (a.offering?.label ?? a.assignment.offering).localeCompare(b.offering?.label ?? b.assignment.offering));
  }, [view.assignments, view.offerings, project]);
  if (!view.assignments) return <Text as="p" textColor="muted">—</Text>;
  if (rows.length === 0) return <Text as="p" textColor="muted" data-testid="fleet-plugin-project-no-offerings">None</Text>;
  return (
    <div className="fleet-machines-dense">
      <Table aria-label="Offerings" data-testid="fleet-plugin-project-offerings">
        <TableHeader>
          <TableRow><TableHead>Offering</TableHead><TableHead>Granted to</TableHead><TableHead>State</TableHead><TableHead>Profiles</TableHead></TableRow>
        </TableHeader>
        <TableBody>
          {rows.map(({ assignment, offering }) => (
            <TableRow key={assignment.name}>
              <TableCell>
                <Tooltip message={assignment.name}><span>{offering?.label ?? assignment.offering}</span></Tooltip>
              </TableCell>
              <TableCell>{assignment.audience.kind === 'all' ? 'All consumer projects' : 'This project'}</TableCell>
              <TableCell><StatusBadge type={assignment.state === 'Active' ? 'success' : 'muted'}>{assignment.state}</StatusBadge></TableCell>
              <TableCell>
                {assignment.profiles.mode === 'AllSupported' && offering ? (
                  <Tooltip message="All the offering's profiles"><span>{offering.allowedProfiles.join(', ') || '—'}</span></Tooltip>
                ) : (
                  profileRestrictionLabel(assignment.profiles)
                )}
              </TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </div>
  );
}

function ProjectServers({ view, project }: { view: MachinesView; project: string }) {
  const base = usePluginBase();
  const servers = useMemo(() => heldServers(view, project), [view, project]);
  if (servers.length === 0) return <Text as="p" textColor="muted" data-testid="fleet-plugin-project-no-servers">None</Text>;
  return (
    <div className="fleet-machines-dense">
      <Table aria-label="Servers" data-testid="fleet-plugin-project-servers">
        <TableHeader>
          <TableRow><TableHead>Server</TableHead><TableHead>State</TableHead><TableHead>Machine</TableHead><TableHead>Pool</TableHead></TableRow>
        </TableHeader>
        <TableBody>
          {servers.map(({ key, server, state, machine }) => (
            <TableRow key={key}>
              <TableCell><ServerLink server={server} base={base} /></TableCell>
              <TableCell>{state ? <CapacityStateBadge state={state} /> : '—'}</TableCell>
              <TableCell>
                {machine ? <Link className="fleet-link" to={machineHref(base, project, machine.namespace, machine.name)}>{machine.name}</Link> : '—'}
              </TableCell>
              <TableCell>
                {server.capacity?.pool ? <Link className="fleet-link" to={capacityHref(base, server.capacity.pool)}>{server.capacity.pool}</Link> : '—'}
              </TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </div>
  );
}

/** What one consumer project has: its offerings, its servers and its Machines. */
export function ProjectView({ view, project }: { view: MachinesView; project: string }) {
  const base = usePluginBase();
  const label = view.projectLabel(project);
  const read = view.projects.find((p) => p.project === project);
  const rows = view.rows.filter((r) => r.project === project);
  return (
    <article className="flex flex-col gap-5" data-testid="fleet-plugin-project-view" aria-labelledby="fleet-project-title">
      <div className="flex flex-col gap-1">
        <Crumbs>{[<Link key="m" className="fleet-link" to={machinesHref(base)}>Machines</Link>, <span key="p">{label}</span>]}</Crumbs>
        <div className="fleet-machines-title">
          <Tooltip message={project} hidden={label === project}>
            <h2 id="fleet-project-title">{label}</h2>
          </Tooltip>
          <Tooltip message="Customer project page">
            <Link className="fleet-machines-portal" to={customerProjectHref(project)} aria-label={`Customer project page for ${label}`} data-testid="fleet-plugin-project-portal">
              <SquareArrowOutUpRight size={14} aria-hidden="true" />
            </Link>
          </Tooltip>
          {!read && view.projects.length > 0 && (
            <Tooltip message="No active Bare Metal ServiceConsumer for this project"><span className="fleet-state" data-attention="unavailable">Not a consumer</span></Tooltip>
          )}
        </div>
      </div>
      <section className="fleet-machines-section" aria-labelledby="fleet-project-offerings">
        <h3 id="fleet-project-offerings">Offerings</h3>
        <ProjectOfferings view={view} project={project} />
      </section>
      <section className="fleet-machines-section" aria-labelledby="fleet-project-servers">
        <h3 id="fleet-project-servers">Servers</h3>
        <ProjectServers view={view} project={project} />
      </section>
      <section className="fleet-machines-section" aria-labelledby="fleet-project-machines">
        <h3 id="fleet-project-machines">Machines</h3>
        {read?.error ? (
          <p><UnreadableText error={read.error} /></p>
        ) : (
          <MachineTable rows={rows} projects={view.projects.map((p) => p.project)} project={project} projectLabel={view.projectLabel} />
        )}
      </section>
    </article>
  );
}

