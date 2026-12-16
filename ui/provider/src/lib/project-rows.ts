// One project's Machines and servers as one list: a Machine and the server
// it is bound to are one row, a server reserved for the project with no
// Machine is a row of its own, and so is a Machine with no server. A planned
// server and the Machine awaiting its delivery are one row too.

import { isReservedFor, projectRef, sameConsumer } from './capacity-state';
import type { ServerStateView } from './server-status';
import type { MachineRow, MachinesView, ServerRef } from './machines';
import { existingMachine, machineTarget, stepProfile, type MachineTarget } from './reserved-machine';
import { reservationFix, stepOffering } from './reserved-offering';
import type { MachineCapacity } from '../types';

/** A server reserved for the project, or bound to one of its Machines. */
export interface HeldServer {
  /** The capacity's namespace/name. */
  key: string;
  server: ServerRef;
  /** Reserved for the project, which cannot use it: what would let it, or why nothing would. */
  fix?: ReturnType<typeof reservationFix>;
  /** Fleet's summary of the server, as the Servers page shows it. */
  state?: ServerStateView;
  /** The Machine an allocation binds to the server. */
  machine?: { namespace: string; name: string };
  /** Reserved and usable with no Machine bound or waiting: what Deliver a machine makes. */
  create?: MachineTarget;
  /** The Machine to create once Open to project has written the offering. */
  afterFix?: MachineTarget;
  /** A planned server binds nothing, so a Machine awaiting delivery pairs with it by what it asks for. */
  awaited?: { profile?: string; location?: string };
}

/** A row of the project's list: a Machine, its server, or both. */
export interface ProjectRow extends MachineRow {
  held?: HeldServer;
}

/** The servers reserved for the project or bound to its Machines. */
export function heldServers(view: MachinesView, project: string): HeldServer[] {
  const byKey = new Map<string, HeldServer>();
  // view.capacities are already joined to their allocations.
  const stateOf = (capacity?: MachineCapacity) => capacity && view.serverState(capacity);
  // The project's Machines, when they were read, show one already waiting on a reserved server's class.
  const read = view.projects.find((p) => p.project === project);
  for (const capacity of view.capacities ?? []) {
    if (!isReservedFor(capacity, project)) continue;
    const key = `${capacity.namespace ?? ''}/${capacity.name}`;
    const server = view.serverFor(capacity);
    const fix = reservationFix(capacity, project, view.offerings, view.assignments, view.profiles);
    const fixOffering = fix && stepOffering(fix);
    const fixProfile = fix && stepProfile(fix, view.profiles, capacity);
    const target = view.allocations && read && machineTarget({ ...capacity, label: server.label }, view.offerings, view.profiles);
    const offering = target && view.offerings?.find((o) => o.name === target.offering);
    const waiting = target && offering && read?.machines && existingMachine({ capacity, project, offering, machines: read.machines, capacities: view.capacities ?? [], allocations: view.allocations ?? [] });
    byKey.set(key, {
      key,
      server,
      state: stateOf(capacity),
      fix,
      create: target && (read?.error || (offering && !waiting)) ? target : undefined,
      afterFix: capacity.location && fixOffering && fixProfile ? { project, capacity, label: server.label, offering: fixOffering, profile: fixProfile, location: capacity.location } : undefined,
      awaited: capacity.planned ? { profile: capacity.expectedProfile, location: capacity.location } : undefined,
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
  return [...byKey.values()];
}

/** A Machine with no server that awaits delivery of what a planned server is expected to be. */
function awaits(row: ProjectRow, awaited: NonNullable<HeldServer['awaited']>): boolean {
  if (!row.name || row.held || row.state?.allocation || row.machine?.metadata.deletionTimestamp) return false;
  const bound = row.machine?.status?.conditions?.find((c) => c.type === 'Bound');
  return bound?.reason === 'AwaitingDelivery' && row.profile === awaited.profile && row.machine?.spec.locationRef?.name === awaited.location;
}

/**
 * The project's rows: each of its Machines, joined to the held server it is
 * bound to, and each held server no Machine read is bound to.
 */
export function projectRows(view: MachinesView, project: string): ProjectRow[] {
  const machines = view.rows.filter((r) => r.project === project);
  const label = view.projectLabel(project);
  const rows: ProjectRow[] = machines.map((row) => ({ ...row }));
  for (const held of heldServers(view, project)) {
    const bound = rows.find((r) => {
      if (!r.name || r.held) return false;
      const ref = r.state?.allocation?.spec.machineCapacityRef;
      if (ref) return `${ref.namespace}/${ref.name}` === held.key;
      return !!held.machine && held.machine.namespace === r.namespace && held.machine.name === r.name;
    });
    const row = bound ?? (held.awaited && rows.find((r) => awaits(r, held.awaited!)));
    if (row) {
      row.held = held;
      // Paired by name alone, the Machine's state names no allocation and so no server.
      row.server ??= held.server;
      continue;
    }
    rows.push({ key: `${project}/server/${held.key}`, project, projectLabel: label, server: held.server, held });
  }
  return rows;
}
