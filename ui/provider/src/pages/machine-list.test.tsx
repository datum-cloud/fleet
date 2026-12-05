import MachineList from './machine-list';
import CapacityList from './capacity-list';
import { FIXTURE_ASSIGNMENTS, FIXTURE_CAPACITIES, FIXTURE_INVENTORY_CAPACITIES, FIXTURE_OFFERINGS, fixtureProfiles } from '../lib/fixtures';
import { inventoryFixture } from '../lib/inventory-fixtures';
import { FIXTURE_ALLOCATIONS, FIXTURE_CONSUMER_PROJECTS, fixtureProjectLabel, fixtureProjectMachines } from '../lib/machine-fixtures';
import { fetchConsumerMachines, machinesCount, mapLimited } from '../lib/machines';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter, Route, Routes, useLocation } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { openSelect, selectOptions } from '../test/field-select';

const BASE = '/plugins/metal-datumapis-com';
const MACHINES = `${BASE}/machines`;
const fetcher = vi.fn<typeof fetch>();

const consumer = (project: string) => ({
  metadata: { name: `metal-${project}`, generation: 1 },
  spec: { serviceRef: { name: 'metal' }, consumerProjectRef: { name: project } },
  status: { phase: 'Active', observedGeneration: 1, conditions: [{ type: 'Ready', status: 'True', observedGeneration: 1 }, { type: 'Suspended', status: 'False', observedGeneration: 1 }] },
});

// The staff proxy answers as staff-portal does: { data } on success, { error } with the status on failure.
function respond({ consumers = 'ok', denied = ['example-project-delta'], allocations = FIXTURE_ALLOCATIONS }: { consumers?: 'ok' | 'denied'; denied?: string[]; allocations?: unknown[] } = {}) {
  fetcher.mockImplementation(async (input) => {
    const url = String(input);
    const data = (body: unknown) => Response.json({ data: body });
    const machines = url.match(/\/projects\/([^/]+)\/control-plane\/apis\/metal\.datumapis\.com\/v1alpha1\/machines\?/);
    if (machines) {
      if (denied.includes(machines[1])) return Response.json({ error: `machines is forbidden in ${machines[1]}` }, { status: 403 });
      return data({ items: fixtureProjectMachines(machines[1]) });
    }
    if (url.includes('/serviceconsumers?')) {
      if (consumers === 'denied') return Response.json({ error: 'forbidden' }, { status: 403 });
      return data({ items: FIXTURE_CONSUMER_PROJECTS.map(consumer) });
    }
    if (url.includes('/machineallocations?')) return data({ items: allocations });
    if (url.includes('/machinecapacities?')) return data({ items: [...FIXTURE_CAPACITIES, ...FIXTURE_INVENTORY_CAPACITIES] });
    if (url.includes('/namespaces/default/devices?')) return data({ items: inventoryFixture.devices });
    if (url.includes('/machineofferings?')) return data({ items: FIXTURE_OFFERINGS });
    if (url.includes('/machineofferingassignments?')) return data({ items: FIXTURE_ASSIGNMENTS });
    if (url.includes('/machineprofiles?')) return data({ items: fixtureProfiles.list() });
    const project = url.match(/\/v1alpha1\/projects\/([^/?]+)$/);
    if (project) {
      const [org, own] = fixtureProjectLabel(project[1]).split(' / ');
      return data({ metadata: { name: project[1], annotations: { 'kubernetes.io/display-name': own } }, spec: { ownerRef: { kind: 'Organization', name: `org-${org}` } } });
    }
    const organization = url.match(/\/organizations\/org-(.+)$/);
    if (organization) return data({ metadata: { name: 'org', annotations: { 'kubernetes.io/display-name': decodeURIComponent(organization[1]) } } });
    return Response.json({ error: 'not found' }, { status: 404 });
  });
}

function Where() {
  const location = useLocation();
  return <output data-testid="location">{location.pathname + location.search}</output>;
}

function renderPage(entry = MACHINES) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[entry]}>
        <Routes>
          <Route path="/plugins/:slug" element={<CapacityList />} />
          <Route path="/plugins/:slug/machines" element={<MachineList />} />
          <Route path="/plugins/:slug/offerings" element={<p>Offerings route</p>} />
        </Routes>
        <Where />
      </MemoryRouter>
    </QueryClientProvider>
  );
}

const machineRow = (table: HTMLElement, name: string) => within(table).getByRole('link', { name }).closest('tr') as HTMLElement;

beforeEach(() => {
  fetcher.mockReset();
  vi.stubGlobal('fetch', fetcher);
  respond();
});
afterEach(() => vi.unstubAllGlobals());

describe('fetchConsumerMachines', () => {
  it('reads each consumer project through its own control plane, and keeps a denied project as unreadable', async () => {
    const projects = await fetchConsumerMachines();
    expect(projects.map((p) => [p.project, p.machines?.length ?? p.error?.status])).toEqual([
      ['example-project-alpha', 5],
      ['example-project-bravo', 4],
      ['example-project-charlie', 3],
      ['example-project-delta', 403],
    ]);
    const reads = fetcher.mock.calls.map(([url]) => String(url)).filter((url) => url.includes('/machines?'));
    expect(reads).toContain('/api/internal/apis/resourcemanager.miloapis.com/v1alpha1/projects/example-project-alpha/control-plane/apis/metal.datumapis.com/v1alpha1/machines?limit=100');
    for (const [, init] of fetcher.mock.calls) expect(init?.method ?? 'GET').toBe('GET');
    expect(machinesCount({ data: projects, error: null })).toBe('12+');
  });

  it('fails as a whole only when the consumer projects cannot be listed, or the session expired', async () => {
    respond({ consumers: 'denied' });
    await expect(fetchConsumerMachines()).rejects.toMatchObject({ status: 403 });
    fetcher.mockImplementation(async () => Response.json({ error: 'expired' }, { status: 401 }));
    await expect(fetchConsumerMachines()).rejects.toMatchObject({ status: 401 });
  });

  it('follows continuation tokens', async () => {
    let page = 0;
    fetcher.mockImplementation(async (input) => {
      const url = String(input);
      if (url.includes('/serviceconsumers?')) return Response.json({ data: { items: [consumer('example-project-alpha')] } });
      page++;
      return Response.json({ data: page === 1 ? { items: fixtureProjectMachines('example-project-alpha').slice(0, 1), metadata: { continue: 'next' } } : { items: fixtureProjectMachines('example-project-alpha').slice(1) } });
    });
    const [alpha] = await fetchConsumerMachines();
    expect(alpha.machines?.map((m) => m.metadata.name)).toEqual(['web-01', 'old-01', 'batch-01', 'reserved-02', 'reserved-05']);
    expect(String(fetcher.mock.calls.at(-1)![0])).toContain('&continue=next');
  });

  it('reads at most six consumer projects at once', async () => {
    const projects = Array.from({ length: 20 }, (_, i) => `example-project-${i}`);
    let open = 0;
    let most = 0;
    fetcher.mockImplementation(async (input) => {
      const url = String(input);
      if (url.includes('/serviceconsumers?')) return Response.json({ data: { items: projects.map(consumer) } });
      open++;
      most = Math.max(most, open);
      await new Promise((resolve) => setTimeout(resolve, 1));
      open--;
      return Response.json({ data: { items: [] } });
    });
    const read = await fetchConsumerMachines();
    expect(read.map((p) => p.project).sort()).toEqual([...projects].sort());
    expect(most).toBe(6);
  });
});

describe('mapLimited', () => {
  it('stops starting items once one rejects', async () => {
    const started: number[] = [];
    const read = mapLimited([0, 1, 2, 3, 4, 5], 2, async (item) => {
      started.push(item);
      await new Promise((resolve) => setTimeout(resolve, item === 0 ? 1 : 5));
      if (item === 0) throw new Error('expired');
      return item;
    });
    await expect(read).rejects.toThrow('expired');
    await new Promise((resolve) => setTimeout(resolve, 30));
    expect(started).toEqual([0, 1]);
  });

  it('keeps the input order', async () => {
    expect(await mapLimited([3, 1, 2], 2, async (item) => { await new Promise((resolve) => setTimeout(resolve, item)); return item * 10; })).toEqual([30, 10, 20]);
  });
});

describe('MachineList', () => {
  it('sits between Capacity and Profiles, active, with a count that marks an unreadable project', async () => {
    renderPage();
    const tab = screen.getByRole('tab', { name: /^Machines/ });
    expect(tab).toHaveAttribute('data-state', 'active');
    expect(screen.getAllByRole('tab').map((t) => t.textContent?.replace(/\d|\+|\?/g, ''))).toEqual(['Capacity', 'Machines', 'Profiles', 'Offerings', 'Inventory', 'Catalog']);
    await waitFor(() => expect(tab).toHaveTextContent('Machines12+'));
  });

  it('lists Machines alone, without the servers reserved for projects', async () => {
    renderPage();
    const table = await screen.findByTestId('fleet-plugin-machine-table');
    await waitFor(() => expect(within(table).getAllByTestId('fleet-plugin-machine-link').map((l) => l.textContent).sort()).toEqual(['app-01', 'batch-01', 'cache-01', 'db-01', 'old-01', 'render-01', 'reserved-01', 'reserved-02', 'reserved-03', 'reserved-04', 'reserved-05', 'web-01']));
    // The unreadable project's row besides the Machines; no reserved server is a row.
    expect(within(table).getAllByRole('row')).toHaveLength(14);
    expect(table).not.toHaveTextContent('central1-baremetal-04');
    expect(table).not.toHaveTextContent('edge1-baremetal-02');
    expect(within(table).queryByTestId('fleet-plugin-capacity-state')).toBeNull();
    expect(within(table).queryByTestId('fleet-plugin-create-machine')).toBeNull();
    expect(selectOptions(screen.getByRole('combobox', { name: 'State' })).map((o) => o.text)).not.toContain('Reserved');
  });

  it('lists every Machine with its project, state in staff words, server, offering and profile', async () => {
    renderPage();
    const table = await screen.findByTestId('fleet-plugin-machine-table');
    await waitFor(() => expect(within(table).getAllByText('Example Org / Alpha').length).toBeGreaterThan(0));
    const web = machineRow(table, 'web-01');
    expect(within(web).getByRole('link', { name: 'web-01' })).toHaveAttribute('href', `${MACHINES}?project=example-project-alpha&namespace=default&machine=web-01`);
    expect(within(web).getByRole('link', { name: 'Example Org / Alpha' })).toHaveAttribute('href', `${MACHINES}?project=example-project-alpha`);
    // The server has its own column, so the state does not repeat it.
    await waitFor(() => expect(within(web).getByTestId('fleet-plugin-machine-state')).toHaveTextContent(/^Running$/));
    // The server is named by its Device and links to it, as on the Capacity tab.
    await waitFor(() => expect(within(web).getByRole('link', { name: 'Compute a01-01' })).toHaveAttribute('href', `${BASE}/inventory?kind=Device&record=example-srv-a01-01&namespace=default`));
    expect(web).toHaveTextContent('Example DC1 metal');
    expect(web).toHaveTextContent('general-purpose-24c-128g');
    // The reason is the state's accessible name; the raw conditions open with it, never in the row.
    expect(within(web).getByTestId('fleet-plugin-machine-state')).toHaveAccessibleName('Running: Bound to its server and handed over.');
    expect(table).not.toHaveTextContent('SyntheticHandoffReady');
    fireEvent.click(within(web).getByTestId('fleet-plugin-machine-state'));
    const popover = await screen.findByTestId('fleet-plugin-machine-state-popover');
    // Plain names first; the conditions are folded behind a closed Details.
    expect(popover).toHaveTextContent('Ready: True · SyntheticHandoffReady');
    expect(popover.querySelector('details')).not.toHaveAttribute('open');

    expect(within(machineRow(table, 'batch-01')).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Waiting for capacity · no servers in pool');
    expect(within(machineRow(table, 'db-01')).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('No offering assigned to this project');
    expect(within(machineRow(table, 'cache-01')).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Profile not found');
    expect(within(machineRow(table, 'render-01')).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Offering suspended');
    expect(within(machineRow(table, 'old-01')).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Release not confirmed');

    // The unreadable project is a row of its own, with the reason in its popover.
    const delta = within(table).getByRole('link', { name: 'Second Example Org / Delta' }).closest('tr')!;
    expect(within(delta).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Unreadable');
    expect(within(delta).getByTestId('fleet-plugin-machine-state')).toHaveAccessibleName(/Permission denied \(403\)/);
    expect(within(delta).getByTestId('fleet-plugin-machine-state')).not.toHaveAccessibleName(/forbidden/);
  });

  it('puts State right after Machine, so a phone reads it without scrolling', async () => {
    renderPage();
    const table = await screen.findByTestId('fleet-plugin-machine-table');
    const headers = within(table).getAllByRole('columnheader').map((h) => h.textContent?.trim());
    expect(headers.slice(0, 3)).toEqual([expect.stringMatching(/^Machine/), expect.stringMatching(/^State/), expect.stringMatching(/^Project/)]);
  });

  it('searches by Machine, project and organization', async () => {
    renderPage();
    const table = await screen.findByTestId('fleet-plugin-machine-table');
    await waitFor(() => expect(within(table).getAllByText('Example Org / Bravo').length).toBeGreaterThan(0));
    const search = screen.getByPlaceholderText('Search Machines, projects, organizations');
    fireEvent.change(search, { target: { value: 'render' } });
    await waitFor(() => expect(within(table).getAllByRole('row')).toHaveLength(2));
    fireEvent.change(search, { target: { value: 'Second Example' } });
    await waitFor(() => expect(within(table).getAllByRole('row')).toHaveLength(5));
    fireEvent.change(search, { target: { value: 'example-project-bravo' } });
    await waitFor(() => expect(within(table).getAllByTestId('fleet-plugin-machine-link').map((l) => l.textContent).sort()).toEqual(['app-01', 'cache-01', 'db-01', 'reserved-01']));
  });

  it('filters by state in the URL, and opens a project from the project filter', async () => {
    renderPage();
    const table = await screen.findByTestId('fleet-plugin-machine-table');
    await waitFor(() => expect(within(machineRow(table, 'render-01')).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Offering suspended'));
    fireEvent.click(within(openSelect(screen.getByRole('combobox', { name: 'State' }))).getByRole('option', { name: 'Offering suspended' }));
    await waitFor(() => expect(within(table).getAllByRole('row')).toHaveLength(2));
    expect(screen.getByTestId('location')).toHaveTextContent(`${MACHINES}?state=Suspended`);
    fireEvent.click(within(openSelect(screen.getByRole('combobox', { name: 'State' }))).getByRole('option', { name: 'All states' }));
    fireEvent.click(within(openSelect(screen.getByRole('combobox', { name: 'Project' }))).getByRole('option', { name: 'Example Org / Bravo' }));
    await waitFor(() => expect(screen.getByTestId('location')).toHaveTextContent(`${MACHINES}?project=example-project-bravo`));
    expect(await screen.findByTestId('fleet-plugin-project-view')).toBeInTheDocument();
  });

  it('says a state filter matches nothing, and clears it', async () => {
    renderPage(`${MACHINES}?state=Releasing`);
    const empty = await screen.findByTestId('fleet-plugin-machine-no-match');
    expect(empty).toHaveTextContent('No Machines are releasing.');
    expect(screen.getByRole('combobox', { name: 'State' })).toHaveTextContent('Releasing');
    fireEvent.click(within(empty).getByRole('button', { name: 'Clear filter' }));
    await waitFor(() => expect(screen.getByTestId('location')).toHaveTextContent(new RegExp(`^${MACHINES}$`)));
    expect(screen.queryByTestId('fleet-plugin-machine-no-match')).toBeNull();
  });

  it('keeps the last Machines when a refresh fails, and says the list is stale', async () => {
    renderPage();
    const table = await screen.findByTestId('fleet-plugin-machine-table');
    await waitFor(() => expect(within(table).getByRole('link', { name: 'web-01' })).toBeInTheDocument());
    respond({ consumers: 'denied' });
    fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
    expect(await screen.findByTestId('fleet-plugin-stale')).toHaveTextContent(/^Not current/);
    expect(within(screen.getByTestId('fleet-plugin-machine-table')).getByRole('link', { name: 'web-01' })).toBeInTheDocument();
    expect(screen.queryByTestId('fleet-plugin-restricted')).toBeNull();
  });

  it('shows the restricted state when the consumer projects cannot be listed', async () => {
    respond({ consumers: 'denied' });
    renderPage();
    expect(await screen.findByTestId('fleet-plugin-restricted')).toHaveTextContent('list the projects that consume Bare Metal');
  });
});

describe('Machine detail', () => {
  it('shows identity, state, the bound server, its capacity and allocation, power and conditions', async () => {
    renderPage(`${MACHINES}?project=example-project-alpha&namespace=default&machine=web-01`);
    const detail = await screen.findByTestId('fleet-plugin-machine-detail');
    expect(within(detail).getByRole('heading', { name: 'web-01' })).toBeInTheDocument();
    await waitFor(() => expect(within(detail).getByTestId('fleet-plugin-machine-state')).toHaveTextContent(/^Running$/));
    const facts = within(detail).getByLabelText('Machine');
    expect(facts).toHaveTextContent('allocation-web-01');
    expect(within(facts).getByTestId('fleet-plugin-machine-power')).toHaveTextContent(/^On/);
    expect(within(facts).getByRole('link', { name: 'example-dc1-metal' })).toHaveAttribute('href', `${BASE}?pool=example-dc1-metal`);
    expect(within(facts).getByRole('link', { name: 'Example DC1 metal' })).toHaveAttribute('href', `${BASE}/offerings?offering=example-dc1-metal`);
    await waitFor(() => expect(within(facts).getByRole('link', { name: 'Example Org / Alpha' })).toHaveAttribute('href', `${MACHINES}?project=example-project-alpha`));
    const conditions = within(detail).getByTestId('fleet-plugin-machine-conditions');
    // Plain names; the types as Fleet wrote them are in each reason's Details.
    expect(within(conditions).getAllByRole('row').map((r) => r.querySelector('td')?.textContent).filter(Boolean)).toEqual(['Ready', 'Bound to a server', 'Accepted', 'Request resolved']);
  });

  it('says what to do next for a Machine waiting on an empty pool', async () => {
    renderPage(`${MACHINES}?project=example-project-alpha&namespace=default&machine=batch-01`);
    const detail = await screen.findByTestId('fleet-plugin-machine-detail');
    await waitFor(() => expect(within(detail).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Waiting for capacity · no servers in pool'));
    expect(within(detail).getByTestId('fleet-plugin-machine-state')).toHaveAccessibleName('Waiting for capacity · no servers in pool: No server is registered in gpu-metal. Next: Servers not registered as capacity');
    // The next step goes somewhere real: the Devices list narrowed to servers not registered as capacity.
    expect(within(detail).getByTestId('fleet-plugin-machine-next')).toHaveAttribute('href', `${BASE}/inventory?kind=Device&capacity=not-capacity`);
    expect(within(detail).queryByText('Power')).toBeNull();
  });

  it('links to Offerings for a project without a grant', async () => {
    renderPage(`${MACHINES}?project=example-project-bravo&namespace=default&machine=db-01`);
    const detail = await screen.findByTestId('fleet-plugin-machine-detail');
    await waitFor(() => expect(within(detail).getByTestId('fleet-plugin-machine-next')).toHaveTextContent('Assign GPU metal'));
    expect(within(detail).getByTestId('fleet-plugin-machine-next')).toHaveAttribute('href', `${BASE}/offerings?offering=gpu-metal`);
  });

  it('tells a profile that does not exist apart, and links to Profiles', async () => {
    renderPage(`${MACHINES}?project=example-project-bravo&namespace=default&machine=cache-01`);
    const detail = await screen.findByTestId('fleet-plugin-machine-detail');
    await waitFor(() => expect(within(detail).getByTestId('fleet-plugin-machine-next')).toHaveTextContent('Open Profiles'));
    expect(within(detail).getByTestId('fleet-plugin-machine-next')).toHaveAttribute('href', `${BASE}/profiles`);
    // The conditions agree with the state: the profile is not found, never "not published yet".
    expect(within(detail).getByTestId('fleet-plugin-machine-state')).toHaveTextContent(/^Profile not found$/);
    const conditions = within(detail).getByTestId('fleet-plugin-machine-conditions');
    const [reason] = within(conditions).getAllByRole('button', { name: /^Profile not found: / });
    expect(detail).not.toHaveTextContent('not published yet');
    fireEvent.click(reason);
    // The raw type and reason are only in Details.
    expect(await screen.findByRole('dialog', { name: 'Profile not found' })).toHaveTextContent(/^No MachineProfile is named memory-heavy-48c-512g\.Details(RequestResolved False · ProfileNotFound|Bound False · MachineProfilePending)/);
  });

  it('reads a deleted Machine whose release is unproven as release not confirmed', async () => {
    renderPage(`${MACHINES}?project=example-project-alpha&namespace=default&machine=old-01`);
    const detail = await screen.findByTestId('fleet-plugin-machine-detail');
    await waitFor(() => expect(within(detail).getByTestId('fleet-plugin-machine-state')).toHaveTextContent(/^Release not confirmed$/));
    expect(within(detail).getByTestId('fleet-plugin-machine-state')).toHaveAttribute('data-kind', 'ReleaseUnproven');
    // The next step opens the server it holds.
    expect(within(detail).getByTestId('fleet-plugin-machine-next')).toHaveTextContent('Open central1-baremetal-08');
    expect(within(detail).getByTestId('fleet-plugin-machine-next')).toHaveAttribute('href', `${BASE}?pool=central-metal`);
    // A power transition with no observed time says so.
    const power = within(detail).getByTestId('fleet-plugin-machine-power');
    expect(power).toHaveTextContent(/^Off → On$/);
    expect(power).toHaveAccessibleName('Off, requested On: Off, time not reported; On requested.');
    // The Ready reason's popover does not repeat its own sentence as a raw line.
    const conditions = within(detail).getByTestId('fleet-plugin-machine-conditions');
    fireEvent.click(within(conditions).getByRole('button', { name: /^Release unproven: / }));
    const reason = await screen.findByRole('dialog', { name: 'Release unproven' });
    expect(within(reason).getByRole('list', { name: 'As Fleet reports it' })).toHaveTextContent(/^Ready False · ReleaseUnproven$/);
  });

  it('reads a Machine whose server the provider took back as Reclaimed, with Fleet\'s message, and offers nothing to bind it again', async () => {
    const taken = "The provider took this Machine's server back when its reservation was removed; this Machine will not be bound again.";
    // The Machines tab: the state, its message in the popover, a filter of its own.
    const { unmount } = renderPage();
    const table = await screen.findByTestId('fleet-plugin-machine-table');
    await waitFor(() => expect(within(machineRow(table, 'reserved-04')).getByTestId('fleet-plugin-machine-state')).toHaveTextContent(/^Reclaimed$/));
    expect(within(machineRow(table, 'reserved-04')).getByTestId('fleet-plugin-machine-state')).toHaveAccessibleName(`Reclaimed: ${taken}`);
    // While the server is being taken back the Machine already reads Reclaimed, beside that server.
    expect(within(machineRow(table, 'reserved-03')).getByTestId('fleet-plugin-machine-state')).toHaveAccessibleName(/^Reclaimed: The provider is taking this Machine's server back/);
    expect(selectOptions(screen.getByRole('combobox', { name: 'State' })).map((o) => o.text)).toContain('Reclaimed');
    unmount();
    // The project's table: no Create Machine or Make usable beside it.
    const project = renderPage(`${MACHINES}?project=example-project-charlie`);
    const view = await screen.findByTestId('fleet-plugin-project-view');
    const projectTable = within(view).getByTestId('fleet-plugin-machine-table');
    await waitFor(() => expect(within(machineRow(projectTable, 'reserved-04')).getByTestId('fleet-plugin-machine-state')).toHaveTextContent(/^Reclaimed$/));
    expect(within(machineRow(projectTable, 'reserved-04')).queryByTestId('fleet-plugin-create-machine')).toBeNull();
    expect(within(machineRow(projectTable, 'reserved-04')).queryByTestId('fleet-plugin-make-usable')).toBeNull();
    project.unmount();
    // The Machine's page: the state and the message, and no next step.
    renderPage(`${MACHINES}?project=example-project-charlie&namespace=default&machine=reserved-04`);
    const detail = await screen.findByTestId('fleet-plugin-machine-detail');
    await waitFor(() => expect(within(detail).getByTestId('fleet-plugin-machine-state')).toHaveAttribute('data-kind', 'Reclaimed'));
    expect(within(detail).getByTestId('fleet-plugin-machine-state')).toHaveAccessibleName(`Reclaimed: ${taken}`);
    expect(within(detail).queryByTestId('fleet-plugin-machine-next')).toBeNull();
  });

  it('says a Machine is not found, or that its project is unreadable', async () => {
    const { unmount } = renderPage(`${MACHINES}?project=example-project-alpha&namespace=default&machine=missing`);
    expect(await screen.findByText('Machine not found')).toBeInTheDocument();
    unmount();
    renderPage(`${MACHINES}?project=example-project-delta&namespace=default&machine=any`);
    const detail = await screen.findByTestId('fleet-plugin-machine-detail');
    await waitFor(() => expect(within(detail).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Unreadable'));
  });
});

describe('Project view', () => {
  it('shows the project, its offerings, and its Machines with the servers it holds, one row per pair', async () => {
    renderPage(`${MACHINES}?project=example-project-alpha`);
    const view = await screen.findByTestId('fleet-plugin-project-view');
    await waitFor(() => expect(within(view).getByRole('heading', { level: 2 })).toHaveTextContent('Example Org / Alpha'));
    const offerings = await within(view).findByTestId('fleet-plugin-project-offerings');
    expect(within(offerings).getAllByRole('row').slice(1).map((r) => r.querySelector('td')?.textContent)).toEqual(['Example DC1 metal', 'GPU metal', 'Standard metal']);
    expect(within(offerings).getAllByTestId('fleet-plugin-project-grant').map((g) => g.textContent)).toEqual(['general-purpose-24c-128g', 'general-purpose-24c-128g', 'general-purpose-24c-128g']);
    expect(within(offerings).getByRole('link', { name: 'GPU metal' })).toHaveAttribute('href', `${BASE}/offerings?offering=gpu-metal`);
    // The project's own Bare Metal page in the staff portal, outside the Bare Metal section.
    expect(within(view).getByTestId('fleet-plugin-project-portal')).toHaveAttribute('href', `/customers/projects/example-project-alpha${BASE}`);
    expect(within(view).getByTestId('fleet-plugin-project-portal')).toHaveAccessibleName('Customer project page for Example Org / Alpha');
    expect(within(view).queryByTestId('fleet-plugin-project-servers')).toBeNull();
    const table = within(view).getByTestId('fleet-plugin-machine-table');
    expect(within(table).getAllByRole('columnheader').map((h) => h.textContent?.trim())).toEqual([
      expect.stringMatching(/^Machine/), expect.stringMatching(/^State/), expect.stringMatching(/^Server/), expect.stringMatching(/^Offering/), expect.stringMatching(/^Profile/), expect.stringMatching(/^Age/),
    ]);
    // Machines and the server reserved for the project with none, ordered by Machine or server name.
    await waitFor(() => expect(within(table).getAllByRole('row')).toHaveLength(7));
    expect(within(table).getAllByTestId('fleet-plugin-machine-link').map((l) => l.textContent)).toEqual(['batch-01', 'old-01', 'reserved-02', 'reserved-05', 'web-01']);
    // A Machine and its server (here on a shared offering) are one row, with the Machine's state alone.
    const web = machineRow(table, 'web-01');
    await waitFor(() => expect(within(web).getByRole('link', { name: 'Compute a01-01' })).toBeInTheDocument());
    expect(within(web).getByTestId('fleet-plugin-machine-state')).toHaveTextContent(/^Running$/);
    expect(within(web).queryByTestId('fleet-plugin-capacity-state')).toBeNull();
    expect(within(table).getAllByText('Compute a01-01')).toHaveLength(1);
    expect(within(machineRow(table, 'old-01')).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Release not confirmed');
    expect(within(machineRow(table, 'old-01')).getByText('central1-baremetal-08')).toBeInTheDocument();
    // A Machine with no server has the server side empty.
    expect(within(machineRow(table, 'batch-01')).getAllByRole('cell')[2]).toHaveTextContent(/^—$/);
    // A server with no Machine shows its state in the Capacity tab's words.
    const edge = within(table).getByText('edge1-baremetal-02').closest('tr')!;
    expect(within(edge).getByTestId('fleet-plugin-capacity-state')).toHaveAttribute('aria-label', 'Reserved: Only Example Org / Alpha can use this server.');
    expect(within(edge).queryByTestId('fleet-plugin-machine-link')).toBeNull();
    expect(within(table).queryByRole('columnheader', { name: /Project|Pool/ })).toBeNull();
  });

  it('shows a suspended grant and an unreadable project without failing the page', async () => {
    const { unmount } = renderPage(`${MACHINES}?project=example-project-charlie`);
    const offerings = await screen.findByTestId('fleet-plugin-project-offerings');
    await waitFor(() => expect(offerings).toHaveTextContent('this project Suspended'));
    const gpu = within(offerings).getByRole('link', { name: 'GPU metal' }).closest('tr')!;
    // Nothing granted reads "—", with the reason in its popover; "Suspended" is said once.
    expect(within(gpu).getByTestId('fleet-plugin-project-grant')).toHaveTextContent(/^—$/);
    expect(within(gpu).getByTestId('fleet-plugin-project-grant')).toHaveAccessibleName(/^Nothing granted: No Active assignment grants a profile/);
    expect(gpu.textContent?.match(/Suspended/gi)).toHaveLength(1);
    unmount();
    renderPage(`${MACHINES}?project=example-project-delta`);
    const view = await screen.findByTestId('fleet-plugin-project-view');
    await waitFor(() => expect(within(view).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Unreadable'));
    expect(within(view).getByTestId('fleet-plugin-project-offerings')).toBeInTheDocument();
  });
});

describe('Project view grants', () => {
  it('explains that an all-projects grant stands while the direct one is suspended', async () => {
    const suspendedDirect = { metadata: { name: 'standard-metal.project.example-project-alpha', generation: 1 }, spec: { machineOfferingRef: { name: 'standard-metal' }, audience: { projectRef: { name: 'example-project-alpha' } }, state: 'Suspended' } };
    const all = FIXTURE_ASSIGNMENTS.find((a) => a.spec.machineOfferingRef.name === 'standard-metal' && a.spec.audience.entitledProjects?.enabled)!;
    respond();
    const original = fetcher.getMockImplementation()!;
    fetcher.mockImplementation(async (input, init) => String(input).includes('/machineofferingassignments?') ? Response.json({ data: { items: [all, suspendedDirect] } }) : original(input, init));
    renderPage(`${MACHINES}?project=example-project-alpha`);
    const offerings = await screen.findByTestId('fleet-plugin-project-offerings');
    const grant = await within(offerings).findByTestId('fleet-plugin-project-grant');
    await waitFor(() => expect(grant).toHaveAccessibleName(/Granted by all consumer projects\.$/));
    // The explanation is on the Suspended badge's own popover, and "Suspended" shows once in the row.
    const row = grant.closest('tr')!;
    expect(row.textContent?.match(/Suspended/gi)).toHaveLength(1);
    const suspended = within(row).getByRole('button', { name: /^Suspended: / });
    expect(suspended).toHaveAccessibleName('Suspended: Suspended. It adds nothing and takes nothing away: Standard metal stays granted by all consumer projects.');
    expect(suspended.closest('[data-union]')).toHaveAttribute('data-union', 'true');
  });
});

describe('Capacity links', () => {
  it("links a bound server's Machine to its detail", async () => {
    renderPage(BASE);
    await waitFor(() =>
      expect(within(screen.getByTestId('fleet-plugin-capacity-table')).getByRole('link', { name: 'web-01' })).toHaveAttribute(
        'href',
        `${MACHINES}?project=example-project-alpha&namespace=default&machine=web-01`
      )
    );
  });
});

describe('Project view: reserved-only offerings', () => {
  it('lists a reserved-only offering the project holds through a reservation, with the class the customer names', async () => {
    renderPage(`${MACHINES}?project=example-project-bravo`);
    const offerings = await screen.findByTestId('fleet-plugin-project-offerings');
    const row = await within(offerings).findByRole('link', { name: 'central-metal-reserved' }).then((link) => link.closest('tr')!);
    expect(row).toHaveAttribute('data-reserved', 'true');
    expect(within(row).getByTestId('fleet-plugin-project-class')).toHaveTextContent('central-metal-reserved');
    expect(within(row).getByTestId('fleet-plugin-project-grant')).toHaveAccessibleName('general-purpose-24c-128g: Granted by a reservation.');
    expect(within(row).getByTestId('fleet-plugin-project-reserved-grant')).toHaveAccessibleName(/^Reserved server: Held while a server in central-metal is reserved for this project, with no assignment\./);
    // Every row names its class.
    expect(within(offerings).getAllByTestId('fleet-plugin-project-class').map((c) => c.textContent)).toEqual(['central-metal-reserved', 'example-dc1-metal', 'standard-metal']);
  });

  it('makes a reserved server usable from the project view, the project then holds the new class, and its Machine is created', async () => {
    const created: { metadata: { name: string } }[] = [];
    const machines: unknown[] = [];
    respond();
    const original = fetcher.getMockImplementation()!;
    fetcher.mockImplementation(async (input, init) => {
      const url = String(input);
      if (init?.method === 'POST' && url.endsWith('/machineofferings')) {
        created.push(JSON.parse(String(init.body)));
        return Response.json({ data: {} });
      }
      if (init?.method === 'POST' && url.endsWith('/projects/example-project-alpha/control-plane/apis/metal.datumapis.com/v1alpha1/namespaces/default/machines')) {
        machines.push(JSON.parse(String(init.body)));
        return Response.json({ data: {} });
      }
      if (url.includes('/machineofferings?')) return Response.json({ data: { items: [...FIXTURE_OFFERINGS, ...created] } });
      // Fleet has published the new class to the project.
      if (url.endsWith('/machineofferings/edge-metal-reserved')) return Response.json({ data: { ...created[0], status: { reservations: [{ project: 'example-project-alpha', published: 'True', reason: 'Published' }] } } });
      if (url.includes('/projects/example-project-alpha/control-plane/apis/locations.miloapis.com/v1alpha1/locations?')) return Response.json({ data: { items: [{ metadata: { name: 'example-location' } }] } });
      return original(input, init);
    });
    renderPage(`${MACHINES}?project=example-project-alpha`);
    const servers = await screen.findByTestId('fleet-plugin-machine-table');
    const action = await within(servers).findByTestId('fleet-plugin-make-usable');
    expect(action.closest('tr')).toHaveTextContent('edge1-baremetal-02');
    fireEvent.click(action);
    const offerings = screen.getByTestId('fleet-plugin-project-offerings');
    await waitFor(() => expect(within(offerings).getByRole('link', { name: 'edge-metal-reserved' })).toBeInTheDocument());
    expect(created).toHaveLength(1);
    expect(created[0]).toMatchObject({ metadata: { name: 'edge-metal-reserved' }, spec: { capacity: { reservedOnly: true, machineCapacities: { namespace: 'fleet-provider', selector: { matchLabels: { 'fleet.datumapis.com/capacity-pool': 'edge-metal' } } } } } });
    await waitFor(() => expect(within(servers).queryByTestId('fleet-plugin-make-usable')).toBeNull());
    // Then the Machine, on its own: the project has one Location.
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent('Created Machine edge1-baremetal-02 for edge1-baremetal-02 in Example Org / Alpha.');
    expect(machines).toEqual([{ apiVersion: 'metal.datumapis.com/v1alpha1', kind: 'Machine', metadata: { name: 'edge1-baremetal-02', namespace: 'default' }, spec: { machineClassRef: { name: 'edge-metal-reserved' }, machineProfileRef: { name: 'general-purpose-24c-128g' }, locationRef: { name: 'example-location' } } }]);
  });
});
