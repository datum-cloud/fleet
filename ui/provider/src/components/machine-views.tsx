import { MachineStateText, MachineTable, nextHref, ProjectLink, ProjectScope, ServerLink, UnreadableText, useMachineHref, usePluginBase } from './machine-table';
import { AssignmentStatusBadge } from './assignment-table';
import { CreateMachineDialog } from './create-machine-dialog';
import { MakeUsable, type ReservationFix } from './make-usable';
import { ResultNote, useResult } from './result-note';
import { CapacityStateBadge, StatePopover } from './state-popover';
import { capacityState, isReservedFor, projectRef, sameConsumer, type CapacityStateView } from '../lib/capacity-state';
import { capacityHref, machinesHref, offeringHref, projectMachinesHref } from '../lib/links';
import { applicableAssignments, conditionLabel, grantFor, MACHINE_REASON, reasonWords, type MachineState, type NextStep } from '../lib/machine-state';
import { readFailure } from '../lib/failure';
import { shortAge, type MachineRow, type MachinesView, type ServerRef } from '../lib/machines';
import { assignmentStatus, holdsByReservation } from '../lib/offerings';
import { existingMachine, machineTarget, stepProfile, type MachineTarget } from '../lib/reserved-machine';
import { reservationFix, stepOffering } from '../lib/reserved-offering';
import type { MachineCapacity } from '../types';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@datum-cloud/datum-ui/table';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { Text } from '@datum-cloud/datum-ui/typography';
import { Button } from '@datum-cloud/datum-ui/button';
import { useContext, useMemo, useState, type ReactNode } from 'react';
import { RefreshCw, SquareArrowOutUpRight } from 'lucide-react';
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
  if (state?.kind === 'ProfileMissing' && PROFILE_PENDING.has(reason)) return { label: 'Profile not found', reason: state.reason };
  return MACHINE_REASON[reason] ?? { label: reasonWords(reason), reason: c.message || reasonWords(reason) };
}

// Plain names lead; the type, status and reason as Fleet wrote them are in each reason's Details.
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
        </div>
      )}
    </section>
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
        </div>
      </div>
      <dl className="fleet-machines-facts" aria-label="Machine">
        {!scoped && <Fact label="Project"><ProjectLink project={project} label={label} base={base} /></Fact>}
        <Fact label="Offering">
          <Tooltip message={row.offering} hidden={row.offering === row.offeringLabel}>
            <Link className="fleet-link" to={offeringHref(base, row.offering)}>{row.offeringLabel}</Link>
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
  /** Reserved for the project, which cannot use it: what would let it, or why nothing would. */
  fix?: ReservationFix;
  /** The Capacity tab's state, with the Machine bound to the server. */
  state?: CapacityStateView;
  machine?: { namespace: string; name: string };
  /** Reserved and usable with no Machine bound or waiting: what Create Machine makes. */
  create?: MachineTarget;
  /** The Machine to create once Make usable has written the offering. */
  afterFix?: MachineTarget;
}

/** The servers reserved for the project or bound to its Machines. */
function heldServers(view: MachinesView, project: string): HeldServer[] {
  const byKey = new Map<string, HeldServer>();
  // view.capacities are already joined to their allocations.
  const stateOf = (capacity?: MachineCapacity) => capacity && capacityState(capacity, { projectLabel: view.projectLabel });
  // The project's Machines, when they were read, show one already waiting on a reserved server's class.
  const read = view.projects.find((p) => p.project === project);
  for (const capacity of view.capacities ?? []) {
    if (!isReservedFor(capacity, project)) continue;
    const key = `${capacity.namespace ?? ''}/${capacity.name}`;
    const server = view.serverFor(capacity);
    const fix = reservationFix(capacity, project, view.offerings, view.assignments, view.profiles);
    const fixOffering = fix && stepOffering(fix);
    const fixProfile = fix && stepProfile(fix, view.profiles, capacity.hardware);
    const target = view.allocations && read && machineTarget({ ...capacity, label: server.label }, view.offerings, view.profiles);
    const offering = target && view.offerings?.find((o) => o.name === target.offering);
    const waiting = target && offering && read?.machines && existingMachine({ capacity, project, offering, machines: read.machines, capacities: view.capacities ?? [], allocations: view.allocations ?? [] });
    byKey.set(key, {
      key,
      server,
      state: stateOf(capacity),
      fix,
      create: target && (read?.error || (offering && !waiting)) ? target : undefined,
      afterFix: fixOffering && fixProfile ? { project, capacity, label: server.label, offering: fixOffering, profile: fixProfile } : undefined,
    });
  }
  for (const allocation of view.allocations ?? []) {
    if (allocation.status?.phase === 'Released' || !sameConsumer(allocation.spec.consumerRef, projectRef(project))) continue;
    const ref = allocation.spec.machineCapacityRef;
    const key = `${ref.namespace}/${ref.name}`;
    const capacity = view.capacities?.find((c) => c.name === ref.name && c.namespace === ref.namespace);
    const existing = byKey.get(key);
    byKey.set(key, { ...existing, key, server: existing?.server ?? view.serverFor(capacity, allocation), state: existing?.state ?? stateOf(capacity), machine: allocation.spec.machineRef });
  }
  return [...byKey.values()].sort((a, b) => a.server.label.localeCompare(b.server.label));
}

/**
 * One row per offering that applies to the project, with what it grants
 * now: assignments add up, so a Suspended direct assignment takes nothing
 * away while an all-projects one is Active. A reserved-only offering applies
 * while a server it selects is reserved for the project, with or without an
 * assignment. Class is the name the customer creates a Machine with.
 */
function ProjectOfferings({ view, project }: { view: MachinesView; project: string }) {
  const base = usePluginBase();
  const rows = useMemo(() => {
    const offerings = new Map((view.offerings ?? []).map((o) => [o.name, o]));
    const held = (view.offerings ?? []).filter((o) => holdsByReservation(o, project, view.capacities)).map((o) => o.name);
    const names = [...new Set([...(view.assignments ?? []).map((a) => a.offering), ...held])];
    return names
      .map((name) => {
        const offering = offerings.get(name);
        const applicable = applicableAssignments(view.assignments ?? [], name, project);
        const grant = offering && grantFor(offering, view.assignments ?? [], project, undefined, view.capacities);
        return { name, offering, applicable, grant };
      })
      .filter((row) => row.applicable.length > 0 || row.grant?.reserved)
      .sort((a, b) => (a.offering?.label ?? a.name).localeCompare(b.offering?.label ?? b.name));
  }, [view.assignments, view.offerings, view.capacities, project]);
  if (!view.assignments) return <Text as="p" textColor="muted">—</Text>;
  if (rows.length === 0) {
    return (
      <StatePopover
        label="—"
        labelText="No offerings"
        reason="No assignment gives this project an offering, directly or for all consumer projects, and no reserved-only offering selects a server reserved for it."
        next={{ text: 'Open Offerings', to: offeringHref(base) }}
        testId="fleet-plugin-project-no-offerings"
      />
    );
  }
  return (
    <div className="fleet-machines-dense">
      <Table aria-label="Offerings" data-testid="fleet-plugin-project-offerings">
        <TableHeader>
          <TableRow><TableHead>Offering</TableHead><TableHead>Class</TableHead><TableHead>Grants</TableHead><TableHead>Assignments</TableHead></TableRow>
        </TableHeader>
        <TableBody>
          {rows.map(({ name, offering, applicable, grant }) => {
            const profiles = grant ? [...grant.profiles].sort() : [];
            const granted = profiles.length > 0 || !!grant?.custom;
            const sources = [...(grant?.reserved ? ['a reservation'] : []), ...(grant?.by ?? []).map(scope)];
            const standing = granted ? sources.join(' and ') : undefined;
            return (
              <TableRow key={name} data-reserved={grant?.reserved ? 'true' : undefined}>
                <TableCell>
                  <Link className="fleet-link" to={offeringHref(base, name)}>{offering?.label ?? name}</Link>
                </TableCell>
                <TableCell>
                  <Tooltip message="The class the customer names when creating a Machine">
                    <span className="font-mono text-xs" data-testid="fleet-plugin-project-class">{name}</span>
                  </Tooltip>
                </TableCell>
                <TableCell>
                  <StatePopover
                    label={granted ? [...profiles, ...(grant?.custom ? ['custom profiles'] : [])].join(', ') : '—'}
                    labelText={granted ? undefined : 'Nothing granted'}
                    attention={granted ? undefined : 'unavailable'}
                    reason={
                      !offering ? `No offering is named ${name}.`
                        : !granted ? 'No Active assignment grants a profile, so the project cannot create Machines from it.'
                          : `Granted by ${standing}.`
                    }
                    testId="fleet-plugin-project-grant"
                  />
                </TableCell>
                <TableCell>
                  <span className="fleet-assignment-list">
                    {grant?.reserved && (
                      <span className="fleet-assignment-item">
                        <StatePopover
                          label="Reserved server"
                          reason={`Held while a server in ${offering?.capacityPool ?? 'its pool'} is reserved for this project, with no assignment. Releasing the last one removes it; Machines already running keep running.`}
                          testId="fleet-plugin-project-reserved-grant"
                        />
                      </span>
                    )}
                    {applicable.map((a) => {
                      // A Suspended assignment shows one Suspended badge, whose popover says what it does here:
                      // beside a grant that stands, it adds nothing and takes nothing away.
                      const covered = a.state === 'Suspended' && granted;
                      const status = a.state === 'Suspended'
                        ? { ...assignmentStatus(a), type: 'muted' as const, label: 'Suspended', reason: covered ? `Suspended. It adds nothing and takes nothing away: ${offering?.label ?? name} stays granted by ${standing}.` : 'Suspended. No new Machines; running ones keep going.' }
                        : assignmentStatus(a);
                      return (
                        <span key={a.name} className="fleet-assignment-item" data-union={covered ? 'true' : undefined}>
                          <span className="fleet-muted">{scope(a)}</span>{' '}
                          <AssignmentStatusBadge status={status} testId="fleet-plugin-project-assignment-status" />
                        </span>
                      );
                    })}
                  </span>
                </TableCell>
              </TableRow>
            );
          })}
        </TableBody>
      </Table>
    </div>
  );
}

const scope = (a: { audience: { kind: string } }) => (a.audience.kind === 'all' ? 'all consumer projects' : 'this project');

function ProjectServers({ view, project }: { view: MachinesView; project: string }) {
  const base = usePluginBase();
  const href = useMachineHref();
  const servers = useMemo(() => heldServers(view, project), [view, project]);
  const { result, show, clear } = useResult();
  const [creating, setCreating] = useState<{ target: MachineTarget; auto?: boolean }>();
  const label = view.projectLabel(project);
  if (servers.length === 0) return <Text as="p" textColor="muted" data-testid="fleet-plugin-project-no-servers">None</Text>;
  return (
    <div className="fleet-machines-dense">
      <ResultNote result={result} onDismiss={clear} />
      <CreateMachineDialog target={creating?.target} auto={creating?.auto} onClose={() => setCreating(undefined)} onDone={show} />
      <Table aria-label="Servers" data-testid="fleet-plugin-project-servers">
        <TableHeader>
          <TableRow><TableHead>Server</TableHead><TableHead>State</TableHead><TableHead>Machine</TableHead><TableHead>Pool</TableHead></TableRow>
        </TableHeader>
        <TableBody>
          {servers.map(({ key, server, state, machine, fix, create, afterFix }) => (
            <TableRow key={key}>
              <TableCell>
                <span className="fleet-name-cell">
                  <ServerLink server={server} base={base} />
                  {fix && server.capacity && <MakeUsable fix={fix} project={label} capacity={server.capacity} onDone={show} onUsable={afterFix && (() => setCreating({ target: afterFix, auto: true }))} />}
                </span>
              </TableCell>
              <TableCell>{state ? <CapacityStateBadge state={state} /> : '—'}</TableCell>
              <TableCell>
                {machine ? <Link className="fleet-link" to={href(project, machine.namespace, machine.name)}>{machine.name}</Link>
                  : create ? (
                    <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link fleet-create-machine" data-testid="fleet-plugin-create-machine" onClick={() => { clear(); setCreating({ target: create }); }}>
                      Create Machine
                    </Button>
                  ) : '—'}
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
  // On the project's own page the host shows the project's name and navigation.
  const scoped = useContext(ProjectScope);
  const label = view.projectLabel(project);
  const read = view.projects.find((p) => p.project === project);
  const rows = view.rows.filter((r) => r.project === project);
  return (
    <article className="flex flex-col gap-5" data-testid="fleet-plugin-project-view" aria-labelledby={scoped ? undefined : 'fleet-project-title'} aria-label={scoped ? label : undefined}>
      {!scoped && <div className="flex flex-col gap-1">
        <Crumbs>{[<Link key="m" className="fleet-link" to={machinesHref(base)}>Machines</Link>, <span key="p">{label}</span>]}</Crumbs>
        <div className="fleet-machines-title">
          <Tooltip message={project} hidden={label === project}>
            <h2 id="fleet-project-title">{label}</h2>
          </Tooltip>
          <Tooltip message="Customer project page">
            <Link className="fleet-machines-portal" to={projectMachinesHref(base, project)} aria-label={`Customer project page for ${label}`} data-testid="fleet-plugin-project-portal">
              <SquareArrowOutUpRight size={14} aria-hidden="true" />
            </Link>
          </Tooltip>
          {!read && view.projects.length > 0 && (
            <Tooltip message="No active Bare Metal ServiceConsumer for this project"><span className="fleet-state" data-attention="unavailable">Not a consumer</span></Tooltip>
          )}
        </div>
      </div>}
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
