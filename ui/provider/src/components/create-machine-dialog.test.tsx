import { CreateMachineDialog } from './create-machine-dialog';
import { FIXTURE_CAPACITIES } from '../lib/fixtures';
import { fetchReservedProjectsMachines } from '../lib/machines';
import type { MachineTarget } from '../lib/reserved-machine';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen, waitFor } from '@testing-library/react';
import { useState } from 'react';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const PROJECT = 'example-project-alpha';
const RESERVED = 'central-metal-reserved';
const fetcher = vi.fn<typeof fetch>();
let locations: { metadata: { name: string } }[] = [];
const capacity = { ...FIXTURE_CAPACITIES[0], spec: { ...FIXTURE_CAPACITIES[0].spec, reservedFor: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: PROJECT } } };
const target: MachineTarget = { project: PROJECT, capacity: { name: capacity.metadata.name, namespace: capacity.metadata.namespace, pool: 'central-metal' }, label: 'Server 1', offering: RESERVED, profile: 'general-purpose-24c-128g', location: 'example-location' };
const consumer = (project: string) => ({
  metadata: { name: `metal-${project}`, generation: 1 },
  spec: { serviceRef: { name: 'metal' }, consumerProjectRef: { name: project } },
  status: { phase: 'Active', observedGeneration: 1, conditions: [{ type: 'Ready', status: 'True', observedGeneration: 1 }, { type: 'Suspended', status: 'False', observedGeneration: 1 }] },
});

beforeEach(() => {
  locations = [{ metadata: { name: 'example-location' } }, { metadata: { name: 'example-location-2' } }];
  fetcher.mockReset();
  vi.stubGlobal('fetch', fetcher);
  fetcher.mockImplementation(async (input, init) => {
    const url = String(input);
    const data = (body: unknown) => Response.json({ data: body });
    if (init?.method === 'POST') return data({});
    if (url.includes('/serviceconsumers?')) return data({ items: [consumer(PROJECT)] });
    if (url.includes('/machines?')) return data({ items: [] });
    if (url.includes('/machineallocations?')) return data({ items: [] });
    if (url.includes('/machinecapacities?')) return data({ items: [capacity] });
    if (url.includes('/locations?')) return data({ items: locations });
    if (url.endsWith(`/machineofferings/${RESERVED}`)) {
      return data({ metadata: { name: RESERVED }, spec: { profilePolicy: { allowedProfiles: [] }, capacity: { machineCapacities: { namespace: 'fleet-provider', selector: { matchLabels: { 'fleet.datumapis.com/capacity-pool': 'central-metal' } } }, reservedOnly: true } }, status: { reservations: [{ project: PROJECT, published: 'True' }] } });
    }
    return Response.json({ error: 'not found' }, { status: 404 });
  });
});
afterEach(() => vi.unstubAllGlobals());

const posts = () => fetcher.mock.calls.filter(([, init]) => init?.method === 'POST');

describe('CreateMachineDialog', () => {
  it('runs on its own again when opened again for the same server', async () => {
    let open: (next: MachineTarget) => void = () => {};
    function Host() {
      const [current, setCurrent] = useState<MachineTarget>();
      open = setCurrent;
      return <CreateMachineDialog target={current} auto onClose={() => setCurrent(undefined)} />;
    }
    render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><MemoryRouter><Host /></MemoryRouter></QueryClientProvider>);
    open(target);
    await waitFor(() => expect(posts()).toHaveLength(1));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    // The Machine is gone again (say the server was released and reserved anew): the next opening runs too.
    open({ ...target });
    await waitFor(() => expect(posts()).toHaveLength(2));
  });
});

describe('CreateMachineDialog Location', () => {
  const show = (next: MachineTarget) =>
    render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><MemoryRouter><CreateMachineDialog target={next} onClose={() => {}} /></MemoryRouter></QueryClientProvider>);

  it("creates the Machine in the server's Location, offering no Location choice even when the project has several", async () => {
    show(target);
    const create = await screen.findByRole('button', { name: 'Deliver' });
    expect(screen.queryByText('Location', { selector: 'label' })).toBeNull();
    expect(screen.queryByRole('combobox')).toBeNull();
    expect(screen.getByTestId('fleet-plugin-create-machine-effect')).toHaveTextContent('in example-location.');
    await waitFor(() => expect(create).toBeEnabled());
    create.click();
    await waitFor(() => expect(posts()).toHaveLength(1));
    expect(JSON.parse(String(posts()[0][1]!.body)).spec.locationRef).toEqual({ name: 'example-location' });
  });

  it('says so, and creates nothing, when the project has no Location of that name', async () => {
    locations = [{ metadata: { name: 'example-location-2' } }];
    show(target);
    expect(await screen.findByTestId('fleet-plugin-create-machine-failed')).toHaveTextContent(`${PROJECT} has no Location example-location.`);
    expect(screen.getByRole('button', { name: 'Deliver' })).toBeDisabled();
    expect(posts()).toHaveLength(0);
  });
});

describe('fetchReservedProjectsMachines', () => {
  it('reads one consumer list for every project, and reads a project that is not an active consumer as unreadable', async () => {
    const read = await fetchReservedProjectsMachines([PROJECT, 'example-project-gone']);
    expect(read).toEqual([{ project: PROJECT, machines: [] }, { project: 'example-project-gone', error: { status: 0 } }]);
    expect(fetcher.mock.calls.filter(([url]) => String(url).includes('/serviceconsumers?'))).toHaveLength(1);
  });
});
