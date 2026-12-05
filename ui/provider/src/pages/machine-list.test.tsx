import MachineList from './machine-list';
import CapacityList from './capacity-list';
import { FIXTURE_ASSIGNMENTS, FIXTURE_CAPACITIES, FIXTURE_INVENTORY_CAPACITIES, FIXTURE_OFFERINGS, fixtureProfiles } from '../lib/fixtures';
import { inventoryFixture } from '../lib/inventory-fixtures';
import { FIXTURE_ALLOCATIONS, FIXTURE_CONSUMER_PROJECTS, fixtureProjectLabel, fixtureProjectMachines } from '../lib/machine-fixtures';
import { fetchConsumerMachines, machinesCount } from '../lib/machines';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter, Route, Routes, useLocation } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { openSelect } from '../test/field-select';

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
      ['example-project-alpha', 2],
      ['example-project-bravo', 3],
      ['example-project-charlie', 1],
      ['example-project-delta', 403],
    ]);
    const reads = fetcher.mock.calls.map(([url]) => String(url)).filter((url) => url.includes('/machines?'));
    expect(reads).toContain('/api/internal/apis/resourcemanager.miloapis.com/v1alpha1/projects/example-project-alpha/control-plane/apis/metal.datumapis.com/v1alpha1/machines?limit=100');
    for (const [, init] of fetcher.mock.calls) expect(init?.method ?? 'GET').toBe('GET');
    expect(machinesCount({ data: projects, error: null })).toBe('6+');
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
    expect(alpha.machines?.map((m) => m.metadata.name)).toEqual(['web-01', 'batch-01']);
    expect(String(fetcher.mock.calls.at(-1)![0])).toContain('&continue=next');
  });
});

describe('MachineList', () => {
  it('sits between Capacity and Profiles, active, with a count that marks an unreadable project', async () => {
    renderPage();
    const tab = screen.getByRole('tab', { name: /^Machines/ });
    expect(tab).toHaveAttribute('data-state', 'active');
    expect(screen.getAllByRole('tab').map((t) => t.textContent?.replace(/\d|\+|\?/g, ''))).toEqual(['Capacity', 'Machines', 'Profiles', 'Offerings', 'Inventory', 'Catalog']);
    await waitFor(() => expect(tab).toHaveTextContent('Machines6+'));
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
    // The raw conditions are only in the state's accessible name and tooltip.
    expect(within(web).getByTestId('fleet-plugin-machine-state')).toHaveAccessibleName(/Ready True · SyntheticHandoffReady/);
    expect(table).not.toHaveTextContent('SyntheticHandoffReady');

    expect(within(machineRow(table, 'batch-01')).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Waiting for capacity · no servers in pool');
    expect(within(machineRow(table, 'db-01')).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('No offering assigned to this project');
    expect(within(machineRow(table, 'cache-01')).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Profile not in the offering');
    expect(within(machineRow(table, 'render-01')).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Offering suspended');

    // The unreadable project is a row of its own, with the reason in its tooltip.
    const delta = within(table).getByRole('link', { name: 'Second Example Org / Delta' }).closest('tr')!;
    expect(within(delta).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Unreadable');
    expect(within(delta).getByTestId('fleet-plugin-machine-state')).toHaveAccessibleName(/Permission denied \(403\)/);
    expect(within(delta).getByTestId('fleet-plugin-machine-state')).not.toHaveAccessibleName(/forbidden/);
  });

  it('searches by Machine, project and organization', async () => {
    renderPage();
    const table = await screen.findByTestId('fleet-plugin-machine-table');
    await waitFor(() => expect(within(table).getAllByText('Example Org / Bravo').length).toBeGreaterThan(0));
    const search = screen.getByPlaceholderText('Search Machines, projects, organizations');
    fireEvent.change(search, { target: { value: 'render' } });
    await waitFor(() => expect(within(table).getAllByRole('row')).toHaveLength(2));
    fireEvent.change(search, { target: { value: 'Second Example' } });
    await waitFor(() => expect(within(table).getAllByRole('row')).toHaveLength(3));
    fireEvent.change(search, { target: { value: 'example-project-bravo' } });
    await waitFor(() => expect(within(table).getAllByRole('row')).toHaveLength(3));
  });

  it('filters by state in the URL, and opens a project from the project filter', async () => {
    renderPage();
    const table = await screen.findByTestId('fleet-plugin-machine-table');
    await waitFor(() => expect(within(machineRow(table, 'render-01')).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Offering suspended'));
    fireEvent.click(within(openSelect(screen.getByRole('combobox', { name: 'State' }))).getByRole('option', { name: 'Offering suspended' }));
    await waitFor(() => expect(within(table).getAllByRole('row')).toHaveLength(2));
    expect(screen.getByTestId('location')).toHaveTextContent(`${MACHINES}?state=Suspended`);
    fireEvent.click(within(openSelect(screen.getByRole('combobox', { name: 'Project' }))).getByRole('option', { name: 'Example Org / Bravo' }));
    await waitFor(() => expect(screen.getByTestId('location')).toHaveTextContent(`${MACHINES}?project=example-project-bravo`));
    expect(await screen.findByTestId('fleet-plugin-project-view')).toBeInTheDocument();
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
    expect(facts).toHaveTextContent('PowerOn');
    expect(within(facts).getByRole('link', { name: 'example-dc1-metal' })).toHaveAttribute('href', `${BASE}?pool=example-dc1-metal`);
    await waitFor(() => expect(within(facts).getByRole('link', { name: 'Example Org / Alpha' })).toHaveAttribute('href', `${MACHINES}?project=example-project-alpha`));
    const conditions = within(detail).getByTestId('fleet-plugin-machine-conditions');
    expect(within(conditions).getAllByRole('row').map((r) => r.querySelector('td')?.textContent).filter(Boolean)).toEqual(['Ready', 'Bound', 'Accepted', 'RequestResolved']);
  });

  it('says what to do next for a Machine waiting on an empty pool', async () => {
    renderPage(`${MACHINES}?project=example-project-alpha&namespace=default&machine=batch-01`);
    const detail = await screen.findByTestId('fleet-plugin-machine-detail');
    await waitFor(() => expect(within(detail).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Waiting for capacity · no servers in pool'));
    expect(within(detail).getByTestId('fleet-plugin-machine-next')).toHaveAttribute('href', `${BASE}?pool=gpu-metal`);
    expect(within(detail).queryByText('Power')).toBeNull();
  });

  it('links to Offerings for a project without a grant', async () => {
    renderPage(`${MACHINES}?project=example-project-bravo&namespace=default&machine=db-01`);
    const detail = await screen.findByTestId('fleet-plugin-machine-detail');
    await waitFor(() => expect(within(detail).getByTestId('fleet-plugin-machine-next')).toHaveTextContent('Assign GPU metal'));
    expect(within(detail).getByTestId('fleet-plugin-machine-next')).toHaveAttribute('href', `${BASE}/offerings`);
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
  it('shows the project, its offerings, the servers it holds and its Machines', async () => {
    renderPage(`${MACHINES}?project=example-project-alpha`);
    const view = await screen.findByTestId('fleet-plugin-project-view');
    await waitFor(() => expect(within(view).getByRole('heading', { level: 2 })).toHaveTextContent('Example Org / Alpha'));
    const offerings = await within(view).findByTestId('fleet-plugin-project-offerings');
    expect(within(offerings).getAllByRole('row').slice(1).map((r) => r.textContent)).toEqual([
      'Example DC1 metalAll consumer projectsActivegeneral-purpose-24c-128g',
      'GPU metalThis projectActivegeneral-purpose-24c-128g',
      'Standard metalAll consumer projectsActivegeneral-purpose-24c-128g',
    ]);
    // The customer's own project page in the staff portal, outside the plugin.
    expect(within(view).getByTestId('fleet-plugin-project-portal')).toHaveAttribute('href', '/customers/projects/example-project-alpha');
    expect(within(view).getByTestId('fleet-plugin-project-portal')).toHaveAccessibleName('Customer project page for Example Org / Alpha');
    const servers = await within(view).findByTestId('fleet-plugin-project-servers');
    // The server it holds and the one reserved for it, each in the Capacity tab's words.
    const stateOf = (name: string) => within(within(servers).getByText(name, { exact: false }).closest('tr')!).getByLabelText(/^[A-Z]/, { selector: '.fleet-state-badge' });
    await waitFor(() => expect(stateOf('Compute a01-01')).toHaveAttribute('data-state', 'in-use'));
    expect(stateOf('Compute a01-01').getAttribute('aria-label')).toMatch(/^In use: Held by web-01 in Example Org \/ Alpha; /);
    expect(stateOf('edge1-baremetal-02')).toHaveAttribute('aria-label', 'Reserved: Only Example Org / Alpha can allocate this server.');
    expect(within(servers).getByRole('link', { name: 'web-01' })).toHaveAttribute('href', `${MACHINES}?project=example-project-alpha&namespace=default&machine=web-01`);
    const table = within(view).getByTestId('fleet-plugin-machine-table');
    expect(within(table).getAllByTestId('fleet-plugin-machine-link').map((l) => l.textContent)).toEqual(['batch-01', 'web-01']);
    expect(within(table).queryByRole('columnheader', { name: /Project/ })).toBeNull();
  });

  it('shows a suspended grant and an unreadable project without failing the page', async () => {
    const { unmount } = renderPage(`${MACHINES}?project=example-project-charlie`);
    const offerings = await screen.findByTestId('fleet-plugin-project-offerings');
    await waitFor(() => expect(offerings).toHaveTextContent('Suspended'));
    expect(screen.getByTestId('fleet-plugin-project-no-servers')).toHaveTextContent('None');
    unmount();
    renderPage(`${MACHINES}?project=example-project-delta`);
    const view = await screen.findByTestId('fleet-plugin-project-view');
    await waitFor(() => expect(within(view).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Unreadable'));
    expect(within(view).getByTestId('fleet-plugin-project-offerings')).toBeInTheDocument();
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
