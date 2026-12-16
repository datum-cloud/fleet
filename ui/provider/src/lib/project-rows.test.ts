import { describe, expect, it } from 'vitest';
import type { MachineRow, MachinesView } from './machines';
import { projectRows } from './project-rows';
import type { MachineCapacity } from '../types';

const PROJECT = 'example-project-alpha';

function planned(name: string): MachineCapacity {
  return { name, namespace: 'default', slot: name, planned: true, expectedProfile: 'example-profile', location: 'example-location', reservedFor: PROJECT } as unknown as MachineCapacity;
}

function machine(name: string, reason: string, profile = 'example-profile', location = 'example-location'): MachineRow {
  return {
    key: `${PROJECT}/default/${name}`,
    project: PROJECT,
    projectLabel: PROJECT,
    namespace: 'default',
    name,
    profile,
    machine: {
      metadata: { name, namespace: 'default' },
      spec: { machineClassRef: { name: 'example-offering' }, machineProfileRef: { name: profile }, locationRef: { name: location } },
      status: { conditions: [{ type: 'Bound', status: 'False', reason }] },
    },
  } as unknown as MachineRow;
}

function view(capacities: MachineCapacity[], rows: MachineRow[]): MachinesView {
  return {
    capacities,
    rows,
    projects: [],
    allocations: [],
    projectLabel: (project: string) => project,
    serverFor: (capacity?: MachineCapacity) => ({ label: capacity?.name ?? '', capacity }),
    serverState: () => ({ stageLabel: 'Planned', health: 'Unknown', label: 'Awaiting delivery', tone: 'neutral', reason: '', raw: [] }),
  } as unknown as MachinesView;
}

describe('projectRows', () => {
  it('puts a planned server and the Machine awaiting its delivery on one row', () => {
    const rows = projectRows(view([planned('example-slot-1')], [machine('example-machine', 'AwaitingDelivery')]), PROJECT);
    expect(rows).toHaveLength(1);
    expect(rows[0].name).toBe('example-machine');
    expect(rows[0].server?.label).toBe('example-slot-1');
  });

  it('pairs each planned server with a different waiting Machine, and leaves the rest on rows of their own', () => {
    const rows = projectRows(
      view(
        [planned('example-slot-1'), planned('example-slot-2'), planned('example-slot-3')],
        [machine('example-machine-a', 'AwaitingDelivery'), machine('example-machine-b', 'AwaitingDelivery')]
      ),
      PROJECT
    );
    expect(rows.map((r) => [r.name, r.server?.label])).toEqual([
      ['example-machine-a', 'example-slot-1'],
      ['example-machine-b', 'example-slot-2'],
      [undefined, 'example-slot-3'],
    ]);
  });

  it('does not pair a Machine that waits for something else', () => {
    for (const other of [machine('m', 'InsufficientCapacity'), machine('m', 'AwaitingDelivery', 'other-profile'), machine('m', 'AwaitingDelivery', 'example-profile', 'other-location')]) {
      expect(projectRows(view([planned('example-slot-1')], [other]), PROJECT)).toHaveLength(2);
    }
  });
});
