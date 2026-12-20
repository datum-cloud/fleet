import MachineList from './machine-list';
import { fixtureServerStatuses } from '../lib/server-status-fixtures';
import CapacityList from './capacity-list';
import { FIXTURE_ASSIGNMENTS, FIXTURE_CAPACITIES, FIXTURE_INVENTORY_CAPACITIES, FIXTURE_OFFERINGS, fixtureProfiles } from '../lib/fixtures';
import { inventoryFixture } from '../lib/inventory-fixtures';
import { deliveredName } from '../lib/reserved-machine';
import { FIXTURE_ALLOCATIONS, FIXTURE_CONSUMER_PROJECTS, fixtureProjectLabel, fixtureProjectMachines } from '../lib/machine-fixtures';
import { fetchConsumerMachines, mapLimited } from '../lib/machines';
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
    if (url.includes('/serverstatuses?')) return data({ items: fixtureServerStatuses() });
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
          <Route path="/plugins/:slug/servers" element={<CapacityList />} />
          <Route path="/plugins/:slug/operations" element={<CapacityList />} />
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
  it('heads the page "Machines", with Refresh beside it, no count and no plugin tabs', async () => {
    renderPage();
    const heading = screen.getByRole('heading', { level: 1, name: 'Machines' });
    await screen.findByTestId('fleet-plugin-machine-table');
    expect(heading).toHaveTextContent(/^Machines$/);
    expect(heading.closest('.fleet-page-head')?.querySelector('.fleet-page-actions')).not.toBeNull();
    expect(screen.queryByRole('tablist')).toBeNull();
  });

  it('speaks of Servers, Machines, Projects and Pools, and reads an allocation-only Machine as allocated, not provisioned', async () => {
    renderPage();
    const table = await screen.findByTestId('fleet-plugin-machine-table');
    await waitFor(() => expect(within(machineRow(table, 'reserved-02')).getByTestId('fleet-plugin-machine-state')).toHaveTextContent(/^Allocated, not provisioned \(customer sees Ready\)$/));
    expect(within(table).getAllByRole('columnheader').map((h) => h.textContent?.trim())).toEqual(
      ['Machine', 'State', 'Project', 'Server', 'Age'].map((name) => expect.stringMatching(new RegExp(`^${name}`)))
    );
    const states = selectOptions(screen.getByRole('combobox', { name: 'State' })).map((o) => o.text);
    expect(states).toContain('Allocated, not provisioned');
    // No API phase or plumbing word in the page's own text; popovers may carry them. The shared
    // machine words ("Waiting for capacity") and the customer's word beside a state are agreed copy.
    const own = (screen.getByTestId('fleet-plugin-machine-list').textContent ?? '').replace(/\(customer sees [^)]*\)|Waiting for capacity/g, '');
    expect(own).not.toMatch(/\bBound\b|capacity|Customer|Class\b/i);
    expect(states.join(' ').replace('Waiting for capacity', '')).not.toMatch(/\bBound\b|capacity/i);
  });

  it('lists Machines alone, without the servers reserved for projects', async () => {
    renderPage();
    const table = await screen.findByTestId('fleet-plugin-machine-table');
    await waitFor(() => expect(within(table).getAllByTestId('fleet-plugin-machine-link').map((l) => l.textContent).sort()).toEqual(['app-01', 'batch-01', 'cache-01', 'db-01', 'old-01', 'render-01', 'reserved-01', 'reserved-02', 'reserved-05', 'web-01']));
    // The unreadable project's row besides the Machines; no reserved server is a row. Machines taken back are listed apart.
    expect(within(table).getAllByRole('row')).toHaveLength(12);
    expect(table).not.toHaveTextContent('central1-baremetal-04');
    expect(table).not.toHaveTextContent('edge1-baremetal-02');
    expect(within(table).queryByTestId('fleet-plugin-capacity-state')).toBeNull();
    expect(within(table).queryByTestId('fleet-plugin-create-machine')).toBeNull();
    expect(selectOptions(screen.getByRole('combobox', { name: 'State' })).map((o) => o.text)).not.toContain('Reserved');
  });

  it('lists every Machine with its project, state in staff words and server, and no offering or profile', async () => {
    renderPage();
    const table = await screen.findByTestId('fleet-plugin-machine-table');
    await waitFor(() => expect(within(table).getAllByText('Example Org / Alpha').length).toBeGreaterThan(0));
    const web = machineRow(table, 'web-01');
    expect(within(web).getByRole('link', { name: 'web-01' })).toHaveAttribute('href', `${MACHINES}?project=example-project-alpha&namespace=default&machine=web-01`);
    expect(within(web).getByRole('link', { name: 'Example Org / Alpha' })).toHaveAttribute('href', `${MACHINES}?project=example-project-alpha`);
    // The server has its own column, so the state does not repeat it.
    await waitFor(() => expect(within(web).getByTestId('fleet-plugin-machine-state')).toHaveTextContent(/^Ready$/));
    // The server is named by its Device and links to it, as on the Servers page.
    await waitFor(() => expect(within(web).getByRole('link', { name: 'Compute a01-01' })).toHaveAttribute('href', `${BASE}/inventory?kind=Device&record=example-srv-a01-01&namespace=default`));
    // Offering and profile are plumbing: neither is a column, nor in the row's text.
    expect(web).not.toHaveTextContent('Example DC1 metal');
    expect(web).not.toHaveTextContent('general-purpose-24c-128g');
    expect(within(table).queryByRole('columnheader', { name: /Offering|Profile/ })).toBeNull();
    // The reason is the state's accessible name; the raw conditions open with it, never in the row.
    expect(within(web).getByTestId('fleet-plugin-machine-state')).toHaveAccessibleName('Ready: Bound to its server and handed over.');
    expect(table).not.toHaveTextContent('SyntheticHandoffReady');
    fireEvent.click(within(web).getByTestId('fleet-plugin-machine-state'));
    const popover = await screen.findByTestId('fleet-plugin-machine-state-popover');
    // Plain names first; the conditions are folded behind a closed Details.
    expect(popover).toHaveTextContent('Ready: True · SyntheticHandoffReady');
    expect(popover.querySelector('details')).not.toHaveAttribute('open');

    expect(within(machineRow(table, 'batch-01')).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Waiting for capacity · no servers in pool');
    expect(within(machineRow(table, 'db-01')).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('No access grant for this project');
    expect(within(machineRow(table, 'cache-01')).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Hardware profile not found');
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
    // Charlie's two Machines taken back match under their own row.
    await waitFor(() => expect(within(table).getAllByRole('row')).toHaveLength(3));
    expect(screen.getByTestId('fleet-plugin-machine-taken-back').querySelector('summary')).toHaveTextContent(/^Taken back \(2\)$/);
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
  it('shows identity, state, the bound server, its capacity and power, with the allocation and conditions behind a closed disclosure', async () => {
    renderPage(`${MACHINES}?project=example-project-alpha&namespace=default&machine=web-01`);
    const detail = await screen.findByTestId('fleet-plugin-machine-detail');
    expect(within(detail).getByRole('heading', { name: 'web-01' })).toBeInTheDocument();
    await waitFor(() => expect(within(detail).getByTestId('fleet-plugin-machine-state')).toHaveTextContent(/^Ready$/));
    const facts = within(detail).getByLabelText('Machine');
    // The allocation id is not a primary fact: it sits with the conditions, behind a disclosure closed by default.
    expect(facts).not.toHaveTextContent('allocation-web-01');
    const disclosure = within(detail).getByTestId('fleet-plugin-machine-details');
    expect(disclosure.tagName).toBe('DETAILS');
    expect(disclosure).not.toHaveAttribute('open');
    expect(disclosure.querySelector('summary')).toHaveTextContent(/^Conditions$/);
    expect(within(disclosure).getByTestId('fleet-plugin-machine-allocation')).toHaveTextContent(/^allocation-web-01$/);
    // Shown once on the page, and only inside the disclosure.
    expect(within(detail).getAllByText('allocation-web-01')).toHaveLength(1);
    expect(disclosure).toContainElement(within(detail).getByText('allocation-web-01'));
    expect(disclosure).toContainElement(within(detail).getByTestId('fleet-plugin-machine-conditions'));
    expect(within(facts).getByTestId('fleet-plugin-machine-power')).toHaveTextContent(/^On/);
    expect(within(facts).getByRole('link', { name: 'example-dc1-metal' })).toHaveAttribute('href', `${BASE}/servers?pool=example-dc1-metal`);
    // The offering is not a primary fact; it sits with the allocation inside the disclosure. The profile stays a fact.
    expect(within(facts).queryByRole('link', { name: 'Example DC1 metal' })).toBeNull();
    expect(facts).not.toHaveTextContent('Offering');
    expect(within(facts).getByText('general-purpose-24c-128g')).toBeInTheDocument();
    expect(within(disclosure).getByTestId('fleet-plugin-machine-offering')).toHaveAttribute('href', `${BASE}/offerings?offering=example-dc1-metal`);
    expect(within(disclosure).getByTestId('fleet-plugin-machine-offering')).toHaveTextContent(/^Example DC1 metal$/);
    await waitFor(() => expect(within(facts).getByRole('link', { name: 'Example Org / Alpha' })).toHaveAttribute('href', `${MACHINES}?project=example-project-alpha`));
    const conditions = within(detail).getByTestId('fleet-plugin-machine-conditions');
    // Plain names; the types as Fleet wrote them are in each reason's Details.
    expect(within(conditions).getAllByRole('row').map((r) => r.querySelector('td')?.textContent).filter(Boolean)).toEqual(['Ready', 'Bound to a server', 'Accepted', 'Request resolved']);
  });

  it('says what to do next for a Machine waiting on an empty pool', async () => {
    renderPage(`${MACHINES}?project=example-project-alpha&namespace=default&machine=batch-01`);
    const detail = await screen.findByTestId('fleet-plugin-machine-detail');
    await waitFor(() => expect(within(detail).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Waiting for capacity · no servers in pool'));
    expect(within(detail).getByTestId('fleet-plugin-machine-state')).toHaveAccessibleName('Waiting for capacity · no servers in pool: No server is registered in gpu-metal. Next: Unregistered servers');
    // The next step goes somewhere real: the Devices list narrowed to servers not registered as capacity.
    expect(within(detail).getByTestId('fleet-plugin-machine-next')).toHaveAttribute('href', `${BASE}/inventory?kind=Device&capacity=not-capacity`);
    expect(within(detail).queryByText('Power')).toBeNull();
  });

  it('links to Offerings for a project without a grant', async () => {
    renderPage(`${MACHINES}?project=example-project-bravo&namespace=default&machine=db-01`);
    const detail = await screen.findByTestId('fleet-plugin-machine-detail');
    await waitFor(() => expect(within(detail).getByTestId('fleet-plugin-machine-next')).toHaveTextContent('Grant GPU metal'));
    expect(within(detail).getByTestId('fleet-plugin-machine-next')).toHaveAttribute('href', `${BASE}/offerings?offering=gpu-metal`);
  });

  it('tells a profile that does not exist apart, and links to Profiles', async () => {
    renderPage(`${MACHINES}?project=example-project-bravo&namespace=default&machine=cache-01`);
    const detail = await screen.findByTestId('fleet-plugin-machine-detail');
    await waitFor(() => expect(within(detail).getByTestId('fleet-plugin-machine-next')).toHaveTextContent('Open Hardware profiles'));
    expect(within(detail).getByTestId('fleet-plugin-machine-next')).toHaveAttribute('href', `${BASE}/offerings?tab=profiles`);
    // The conditions agree with the state: the profile is not found, never "not published yet".
    expect(within(detail).getByTestId('fleet-plugin-machine-state')).toHaveTextContent(/^Hardware profile not found \(customer sees Pending\)$/);
    const conditions = within(detail).getByTestId('fleet-plugin-machine-conditions');
    const [reason] = within(conditions).getAllByRole('button', { name: /^Hardware profile not found: / });
    expect(detail).not.toHaveTextContent('not published yet');
    fireEvent.click(reason);
    // The raw type and reason are only in Details.
    expect(await screen.findByRole('dialog', { name: 'Hardware profile not found' })).toHaveTextContent(/^No MachineProfile is named memory-heavy-48c-512g\.Details(RequestResolved False · ProfileNotFound|Bound False · MachineProfilePending)/);
  });

  it('reads a deleted Machine whose release is unproven as release not confirmed', async () => {
    renderPage(`${MACHINES}?project=example-project-alpha&namespace=default&machine=old-01`);
    const detail = await screen.findByTestId('fleet-plugin-machine-detail');
    await waitFor(() => expect(within(detail).getByTestId('fleet-plugin-machine-state')).toHaveTextContent(/^Release not confirmed \(customer sees Releasing\)$/));
    expect(within(detail).getByTestId('fleet-plugin-machine-state')).toHaveAttribute('data-kind', 'ReleaseUnproven');
    // The next step opens the server it holds.
    expect(within(detail).getByTestId('fleet-plugin-machine-next')).toHaveTextContent('Open central1-baremetal-08');
    expect(within(detail).getByTestId('fleet-plugin-machine-next')).toHaveAttribute('href', `${BASE}/servers?pool=central-metal`);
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

  it('reads a Machine whose server the provider took back as Taken back, with Fleet\'s message, and offers nothing to bind it again', async () => {
    const taken = "The provider took this Machine's server back when its reservation was removed; this Machine will not be bound again.";
    // The Machines tab: the state, its message in the popover, a filter of its own.
    const { unmount } = renderPage();
    await screen.findByTestId('fleet-plugin-machine-table');
    const table = await screen.findByTestId('fleet-plugin-machine-taken-back-table');
    await waitFor(() => expect(within(machineRow(table, 'reserved-04')).getByTestId('fleet-plugin-machine-state')).toHaveTextContent(/^Taken back$/));
    expect(within(machineRow(table, 'reserved-04')).getByTestId('fleet-plugin-machine-state')).toHaveAccessibleName(`Taken back: ${taken}`);
    // While the server is being taken back the Machine already reads Taken back, beside that server.
    expect(within(machineRow(table, 'reserved-03')).getByTestId('fleet-plugin-machine-state')).toHaveAccessibleName(/^Taken back: The provider is taking this Machine's server back/);
    expect(selectOptions(screen.getByRole('combobox', { name: 'State' })).map((o) => o.text)).toContain('Taken back');
    unmount();
    // The project's table: no Deliver a machine or Open to project beside it.
    const project = renderPage(`${MACHINES}?project=example-project-charlie`);
    const view = await screen.findByTestId('fleet-plugin-project-view');
    const projectTable = await within(view).findByTestId('fleet-plugin-machine-taken-back-table');
    await waitFor(() => expect(within(machineRow(projectTable, 'reserved-04')).getByTestId('fleet-plugin-machine-state')).toHaveTextContent(/^Taken back$/));
    expect(within(machineRow(projectTable, 'reserved-04')).queryByTestId('fleet-plugin-create-machine')).toBeNull();
    expect(within(machineRow(projectTable, 'reserved-04')).queryByTestId('fleet-plugin-make-usable')).toBeNull();
    // Never waiting for a server, and no reservation menu: not even reserved-03, whose server is still being taken back.
    for (const name of ['reserved-03', 'reserved-04']) {
      expect(machineRow(projectTable, name)).not.toHaveTextContent(/Waiting/);
      expect(within(machineRow(projectTable, name)).queryByTestId('fleet-plugin-row-menu')).toBeNull();
    }
    project.unmount();
    // The Machine's page: the state and the message, and no next step.
    renderPage(`${MACHINES}?project=example-project-charlie&namespace=default&machine=reserved-04`);
    const detail = await screen.findByTestId('fleet-plugin-machine-detail');
    await waitFor(() => expect(within(detail).getByTestId('fleet-plugin-machine-state')).toHaveAttribute('data-kind', 'Reclaimed'));
    expect(within(detail).getByTestId('fleet-plugin-machine-state')).toHaveAccessibleName(`Taken back: ${taken}`);
    expect(within(detail).queryByTestId('fleet-plugin-machine-next')).toBeNull();
    expect(within(detail).queryByTestId('fleet-plugin-machine-server-menu')).toBeNull();
    expect(detail).not.toHaveTextContent(/Waiting/);
  });

  it('lists Machines taken back after the others, closed under one "Taken back (N)" row that follows search, never deleting them', async () => {
    const { unmount } = renderPage();
    const table = await screen.findByTestId('fleet-plugin-machine-table');
    const section = await screen.findByTestId('fleet-plugin-machine-taken-back');
    // After the table, closed, with the count; the active table does not list them.
    expect(section.tagName).toBe('DETAILS');
    expect(section).not.toHaveAttribute('open');
    expect(section.querySelector('summary')).toHaveTextContent(/^Taken back \(2\)$/);
    expect(table.compareDocumentPosition(section) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    await waitFor(() => expect(within(table).getAllByTestId('fleet-plugin-machine-link').length).toBeGreaterThan(0));
    expect(within(table).queryByRole('link', { name: 'reserved-04' })).toBeNull();
    // Opened, each is a row like any other, and its page stays reachable.
    fireEvent.click(section.querySelector('summary')!);
    expect(section).toHaveAttribute('open');
    const taken = within(section).getByTestId('fleet-plugin-machine-taken-back-table');
    expect(within(taken).getAllByTestId('fleet-plugin-machine-link').map((l) => l.textContent).sort()).toEqual(['reserved-03', 'reserved-04']);
    expect(within(taken).getByRole('link', { name: 'reserved-04' })).toHaveAttribute('href', `${MACHINES}?project=example-project-charlie&namespace=default&machine=reserved-04`);
    // The table's search narrows them too, and hides the row when none matches.
    const search = screen.getByPlaceholderText('Search Machines, projects, organizations');
    fireEvent.change(search, { target: { value: 'reserved-04' } });
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-machine-taken-back').querySelector('summary')).toHaveTextContent(/^Taken back \(1\)$/));
    fireEvent.change(search, { target: { value: 'web-01' } });
    await waitFor(() => expect(screen.queryByTestId('fleet-plugin-machine-taken-back')).toBeNull());
    unmount();
    // Filtered to Taken back, the table itself lists them, with no second section.
    renderPage(`${MACHINES}?state=Reclaimed`);
    const filtered = await screen.findByTestId('fleet-plugin-machine-table');
    await waitFor(() => expect(within(filtered).getAllByTestId('fleet-plugin-machine-link').map((l) => l.textContent).sort()).toEqual(['reserved-03', 'reserved-04']));
    expect(screen.queryByTestId('fleet-plugin-machine-taken-back')).toBeNull();
    // Nothing is ever deleted.
    expect(fetcher.mock.calls.filter(([, init]) => init?.method && init.method !== 'GET')).toEqual([]);
  });

  it('opens Taken back, with no "No Machines" above it, for a project whose Machines were all taken back', async () => {
    const original = fetcher.getMockImplementation()!;
    fetcher.mockImplementation(async (input, init) =>
      /\/projects\/example-project-charlie\/control-plane\/apis\/metal\.datumapis\.com\/v1alpha1\/machines\?/.test(String(input))
        ? Response.json({ data: { items: fixtureProjectMachines('example-project-charlie').filter((m) => m.metadata.name !== 'render-01') } })
        : original(input, init));
    renderPage(`${MACHINES}?project=example-project-charlie`);
    const view = await screen.findByTestId('fleet-plugin-project-view');
    const section = await within(view).findByTestId('fleet-plugin-machine-taken-back');
    expect(section).toHaveAttribute('open');
    expect(section.querySelector('summary')).toHaveTextContent(/^Taken back \(2\)$/);
    expect(within(view).getByTestId('fleet-plugin-machine-table')).not.toBeVisible();
    expect(view).not.toHaveTextContent('No Machines');
    expect(within(section).getAllByTestId('fleet-plugin-machine-link').map((l) => l.textContent).sort()).toEqual(['reserved-03', 'reserved-04']);
  });

  it('opens Taken back, with no "No Machines" above it, when the search matches only Machines taken back, and closes it again when it matches others', async () => {
    renderPage();
    const table = await screen.findByTestId('fleet-plugin-machine-table');
    await waitFor(() => expect(within(table).getByRole('link', { name: 'web-01' })).toBeInTheDocument());
    expect(screen.getByTestId('fleet-plugin-machine-taken-back')).not.toHaveAttribute('open');
    const search = screen.getByPlaceholderText('Search Machines, projects, organizations');
    fireEvent.change(search, { target: { value: 'reserved-04' } });
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-machine-taken-back')).toHaveAttribute('open'));
    expect(screen.getByTestId('fleet-plugin-machine-table')).not.toBeVisible();
    expect(screen.getByTestId('fleet-plugin-machine-list')).not.toHaveTextContent('No Machines');
    expect(within(screen.getByTestId('fleet-plugin-machine-taken-back')).getByRole('link', { name: 'reserved-04' })).toBeInTheDocument();
    fireEvent.change(search, { target: { value: 'reserved-0' } });
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-machine-table')).toBeVisible());
    expect(screen.getByTestId('fleet-plugin-machine-taken-back')).not.toHaveAttribute('open');
  });

  it('collapses a project\'s Machines taken back the same way', async () => {
    renderPage(`${MACHINES}?project=example-project-charlie`);
    const view = await screen.findByTestId('fleet-plugin-project-view');
    const section = await within(view).findByTestId('fleet-plugin-machine-taken-back');
    expect(section).not.toHaveAttribute('open');
    expect(section.querySelector('summary')).toHaveTextContent(/^Taken back \(2\)$/);
    const table = within(view).getByTestId('fleet-plugin-machine-table');
    expect(within(table).queryByRole('link', { name: 'reserved-03' })).toBeNull();
    expect(within(table).queryByRole('link', { name: 'reserved-04' })).toBeNull();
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
  it('shows the project and its Machines with the servers it holds, one row per pair, and no Offerings table', async () => {
    renderPage(`${MACHINES}?project=example-project-alpha`);
    const view = await screen.findByTestId('fleet-plugin-project-view');
    await waitFor(() => expect(within(view).getByRole('heading', { level: 2 })).toHaveTextContent('Example Org / Alpha'));
    // The Machines table is the page: no Offerings table and no section headings above it.
    expect(within(view).queryByTestId('fleet-plugin-project-offerings')).toBeNull();
    expect(within(view).queryByRole('table', { name: 'Offerings' })).toBeNull();
    expect(within(view).queryByRole('heading', { level: 3 })).toBeNull();
    // The project's own Bare Metal page in the staff portal, outside the Bare Metal section.
    expect(within(view).getByTestId('fleet-plugin-project-portal')).toHaveAttribute('href', `/customers/projects/example-project-alpha${BASE}`);
    expect(within(view).getByTestId('fleet-plugin-project-portal')).toHaveAccessibleName('Project page for Example Org / Alpha');
    expect(within(view).queryByTestId('fleet-plugin-project-servers')).toBeNull();
    const table = within(view).getByTestId('fleet-plugin-machine-table');
    expect(within(table).getAllByRole('columnheader').map((h) => h.textContent?.trim())).toEqual([
      expect.stringMatching(/^Machine/), expect.stringMatching(/^State/), expect.stringMatching(/^Server/), expect.stringMatching(/^Age/),
    ]);
    // Machines and the servers reserved for the project with none (one of them planned), ordered by Machine or server name.
    await waitFor(() => expect(within(table).getAllByRole('row')).toHaveLength(8));
    expect(within(table).getByText('example-plan-a02-u35').closest('tr')).toHaveTextContent('Awaiting delivery');
    expect(within(table).getAllByTestId('fleet-plugin-machine-link').map((l) => l.textContent)).toEqual(['batch-01', 'old-01', 'reserved-02', 'reserved-05', 'web-01']);
    // A Machine and its server (here on a shared offering) are one row, with the Machine's state alone.
    const web = machineRow(table, 'web-01');
    await waitFor(() => expect(within(web).getByRole('link', { name: 'Compute a01-01' })).toBeInTheDocument());
    expect(within(web).getByTestId('fleet-plugin-machine-state')).toHaveTextContent(/^Ready$/);
    expect(within(web).queryByTestId('fleet-plugin-capacity-state')).toBeNull();
    expect(within(table).getAllByText('Compute a01-01')).toHaveLength(1);
    expect(within(machineRow(table, 'old-01')).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Release not confirmed');
    expect(within(machineRow(table, 'old-01')).getByText('central1-baremetal-08')).toBeInTheDocument();
    // A Machine with no server has the server side empty.
    expect(within(machineRow(table, 'batch-01')).getAllByRole('cell')[2]).toHaveTextContent(/^—$/);
    // A server with no Machine shows its state in the Servers page's words.
    const edge = within(table).getByText('edge1-baremetal-02').closest('tr')!;
    expect(within(edge).getByTestId('fleet-plugin-capacity-state')).toHaveAttribute('aria-label', 'Offered: Only Example Org / Alpha can use this server.');
    expect(within(edge).queryByTestId('fleet-plugin-machine-link')).toBeNull();
    expect(within(table).queryByRole('columnheader', { name: /Project|Pool/ })).toBeNull();
  });

  it('shows an unreadable project without failing the page', async () => {
    renderPage(`${MACHINES}?project=example-project-delta`);
    const view = await screen.findByTestId('fleet-plugin-project-view');
    await waitFor(() => expect(within(view).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Unreadable'));
  });
});

describe('Phone columns', () => {
  it('marks every Machines table, the Taken back table and the Servers table for phone columns: the first three fill a phone, the rest scroll', async () => {
    const { unmount } = renderPage();
    const all = await screen.findByTestId('fleet-plugin-machine-table');
    expect(all).toHaveClass('fleet-phone-columns');
    expect(within(all).getAllByRole('columnheader').slice(0, 3).map((h) => h.textContent?.trim())).toEqual([expect.stringMatching(/^Machine/), expect.stringMatching(/^State/), expect.stringMatching(/^Project/)]);
    expect(await screen.findByTestId('fleet-plugin-machine-taken-back-table')).toHaveClass('fleet-phone-columns');
    unmount();
    const project = renderPage(`${MACHINES}?project=example-project-alpha`);
    const view = await screen.findByTestId('fleet-plugin-project-view');
    const table = within(view).getByTestId('fleet-plugin-machine-table');
    expect(table).toHaveClass('fleet-phone-columns');
    // Machine, State and Server are the first three, the ones a phone shows before any scroll.
    expect(within(table).getAllByRole('columnheader').slice(0, 3).map((h) => h.textContent?.trim())).toEqual([expect.stringMatching(/^Machine/), expect.stringMatching(/^State/), expect.stringMatching(/^Server/)]);
    project.unmount();
    renderPage(`${BASE}?tab=all`);
    const servers = await screen.findByTestId('fleet-plugin-capacity-table');
    expect(servers).toHaveClass('fleet-phone-columns');
    // An unreserved server a Machine uses names that Machine's project in the Customer column.
    await waitFor(() => expect(within(servers).getByText('central1-baremetal-02').closest('tr')!.querySelector('[data-testid="fleet-plugin-capacity-machine-project"]')).toHaveAttribute('href', `${MACHINES}?project=example-project-bravo`));
    const reserved = within(servers).getByText('central1-baremetal-04').closest('tr')!;
    expect(reserved.querySelector('[data-testid="fleet-plugin-capacity-machine-project"]')).toBeNull();
  });
});

describe('Capacity links', () => {
  it("links a bound server's Machine to its detail", async () => {
    renderPage(`${BASE}?tab=all`);
    await waitFor(() =>
      expect(within(screen.getByTestId('fleet-plugin-capacity-table')).getByRole('link', { name: 'web-01' })).toHaveAttribute(
        'href',
        `${MACHINES}?project=example-project-alpha&namespace=default&machine=web-01`
      )
    );
  });
});

describe('Project view: a reserved server made usable', () => {
  it('makes a reserved server usable from the project view, and its Machine is created', async () => {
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
    await waitFor(() => expect(created).toHaveLength(1));
    expect(created[0]).toMatchObject({ metadata: { name: 'edge-metal-reserved' }, spec: { capacity: { reservedOnly: true, machineCapacities: { namespace: 'fleet-provider', selector: { matchLabels: { 'fleet.datumapis.com/capacity-pool': 'edge-metal' } } } } } });
    await waitFor(() => expect(within(servers).queryByTestId('fleet-plugin-make-usable')).toBeNull());
    // Then the Machine, on its own: the project has one Location.
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(`Created Machine ${deliveredName(FIXTURE_CAPACITIES.find((c) => c.metadata.name === 'edge1-baremetal-02')!.metadata, 'example-project-alpha')} for edge1-baremetal-02 in Example Org / Alpha.`);
    expect(machines).toEqual([{ apiVersion: 'metal.datumapis.com/v1alpha1', kind: 'Machine', metadata: { name: deliveredName(FIXTURE_CAPACITIES.find((c) => c.metadata.name === 'edge1-baremetal-02')!.metadata, 'example-project-alpha'), namespace: 'default' }, spec: { machineClassRef: { name: 'edge-metal-reserved' }, machineProfileRef: { name: 'general-purpose-24c-128g' }, locationRef: { name: 'example-location' } } }]);
  });
});
