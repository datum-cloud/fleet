import { afterEach, describe, expect, it, vi } from 'vitest';
import { activeCustomers, projectLabel, reserveCapacity, withBinding } from './reservation';
import { PROVIDER_PROJECT } from './api';
import { FIXTURE_CAPACITIES } from './fixtures';
import { toMachineCapacity } from '../types';

describe('capacity reservation view', () => {
  const consumer = {
    metadata: { name: 'consumer', generation: 2 },
    spec: { serviceRef: { name: 'metal' }, consumerProjectRef: { name: 'customer' } },
    status: { phase: 'Active', observedGeneration: 2, conditions: [{ type: 'Ready', status: 'True', observedGeneration: 2 }, { type: 'Suspended', status: 'False', observedGeneration: 2 }] },
  };

  it('offers only unique, approved, unsuspended customers of Metal', () => {
    expect(
      activeCustomers([
        consumer,
        consumer,
        { ...consumer, spec: { ...consumer.spec, serviceRef: { name: 'another' } } },
        { ...consumer, status: { ...consumer.status, phase: 'PendingApproval' } },
        { ...consumer, status: { ...consumer.status, conditions: [] } },
        { ...consumer, metadata: { ...consumer.metadata, generation: 3 } },
        { ...consumer, spec: { ...consumer.spec, consumerProjectRef: { name: PROVIDER_PROJECT } } },
      ])
    ).toEqual(['customer']);
  });

  it('labels a project by its organization and its display name, then description, then name', () => {
    const project = (annotations?: Record<string, string>, owner?: string) => ({ metadata: { name: 'project-abc12', annotations }, spec: owner ? { ownerRef: { kind: 'Organization', name: owner } } : undefined });
    const organization = { metadata: { name: 'org-1', annotations: { 'kubernetes.io/display-name': 'Acme Inc' } } };
    expect(projectLabel(project({ 'kubernetes.io/display-name': 'Edge', 'kubernetes.io/description': 'Older' }, 'org-1'), organization)).toBe('Acme Inc / Edge');
    expect(projectLabel(project({ 'kubernetes.io/display-name': ' ', 'kubernetes.io/description': 'Older' }, 'org-1'))).toBe('org-1 / Older');
    expect(projectLabel(project())).toBe('project-abc12');
    expect(projectLabel({ metadata: { name: 'project-abc12' }, spec: { ownerRef: { kind: 'User', name: 'someone' } } })).toBe('project-abc12');
  });

  it('reads the reservation from the capacity', () => {
    const raw = FIXTURE_CAPACITIES[0];
    const reserved = { ...raw, spec: { ...raw.spec, reservedFor: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: 'customer' } } };
    expect(toMachineCapacity(reserved).reservedFor).toBe('customer');
    expect(toMachineCapacity(raw).reservedFor).toBeUndefined();
  });

  const capacity = { ...toMachineCapacity(FIXTURE_CAPACITIES[0]), deviceUID: 'asset' };
  const allocation = {
    metadata: { name: 'alloc', labels: { 'fleet.datumapis.com/device-uid': 'asset' } },
    spec: {
      consumerRef: { kind: 'Project', apiGroup: 'resourcemanager.miloapis.com', name: 'customer' },
      deviceRef: { name: capacity.device! },
      machineRef: { namespace: 'work', name: 'database' },
      machineCapacityRef: { name: capacity.name, namespace: capacity.namespace! },
    },
    status: { phase: 'Active' },
  };

  it('joins the bound Machine only to its own server and ignores released history', () => {
    expect(withBinding(capacity, [allocation, { ...allocation, status: { phase: 'Released' } }])).toMatchObject({ machine: 'database', machineNamespace: 'work', machineProject: 'customer' });
    expect(withBinding({ ...capacity, deviceUID: 'replacement' }, [allocation]).machine).toBeUndefined();
    expect(withBinding(capacity, [{ ...allocation, spec: { ...allocation.spec, machineCapacityRef: { name: capacity.name, namespace: 'other' } } }]).machine).toBeUndefined();
  });

  it('never shows unread or conflicting allocations as an idle server', () => {
    expect(withBinding(capacity).bindingUnknown).toBe(true);
    expect(withBinding(capacity, [allocation, allocation]).bindingUnknown).toBe(true);
    expect(withBinding(capacity, []).bindingUnknown).toBeUndefined();
  });

  afterEach(() => vi.unstubAllGlobals());

  it('reserves with a typed project reference and clears with null', async () => {
    const fetch = vi.fn(async () => new Response(JSON.stringify({ data: {} }), { status: 200 }));
    vi.stubGlobal('fetch', fetch);
    await reserveCapacity({ capacity: { name: 'capacity-a', namespace: 'default' }, project: 'customer' });
    await reserveCapacity({ capacity: { name: 'capacity-a', namespace: 'default' } });
    const [[url, reserve], [, clear]] = fetch.mock.calls as unknown as [string, RequestInit][];
    expect(url).toMatch(/\/namespaces\/default\/machinecapacities\/capacity-a$/);
    expect(reserve).toMatchObject({ method: 'PATCH', headers: { 'Content-Type': 'application/merge-patch+json' } });
    expect(JSON.parse(reserve.body as string)).toEqual({ spec: { reservedFor: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: 'customer' } } });
    expect(JSON.parse(clear.body as string)).toEqual({ spec: { reservedFor: null } });
  });
});
