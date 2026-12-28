import ProjectMachines from './project-machines';
import { fixtureServerStatuses } from '../lib/server-status-fixtures';
import ProjectMachineDetail from './project-machine-detail';
import { FIXTURE_ASSIGNMENTS, FIXTURE_CAPACITIES, FIXTURE_INVENTORY_CAPACITIES, FIXTURE_OFFERINGS, fixtureProfiles } from '../lib/fixtures';
import { inventoryFixture } from '../lib/inventory-fixtures';
import { deliveredName } from '../lib/reserved-machine';
import { FIXTURE_ALLOCATIONS, FIXTURE_CONSUMER_PROJECTS, fixtureProjectLabel, fixtureProjectMachines } from '../lib/machine-fixtures';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter, Route, Routes, useLocation } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { RESERVE_WORDS } from '../../../shared/wording';
import { closeSelect, openSelect } from '../test/field-select';

const SLUG = 'metal-datumapis-com';
const SECTION = `/plugins/${SLUG}`;
const page = (project: string) => `/customers/projects/${project}/plugins/${SLUG}`;
const fetcher = vi.fn<typeof fetch>();

const consumer = (project: string) => ({
  metadata: { name: `metal-${project}`, generation: 1 },
  spec: { serviceRef: { name: 'metal' }, consumerProjectRef: { name: project } },
  status: { phase: 'Active', observedGeneration: 1, conditions: [{ type: 'Ready', status: 'True', observedGeneration: 1 }, { type: 'Suspended', status: 'False', observedGeneration: 1 }] },
});

// The staff proxy answers as staff-portal does: { data } on success, { error } with the status on failure.
function respond({ consumers = 200, reserve = true }: { consumers?: number; reserve?: boolean } = {}) {
  fetcher.mockImplementation(async (input) => {
    const url = String(input);
    const data = (body: unknown) => Response.json({ data: body });
    const machines = url.match(/\/projects\/([^/]+)\/control-plane\/apis\/metal\.datumapis\.com\/v1alpha1\/machines\?/);
    if (machines) {
      try {
        return data({ items: fixtureProjectMachines(machines[1]) });
      } catch {
        return Response.json({ error: `machines is forbidden in ${machines[1]}` }, { status: 403 });
      }
    }
    if (url.includes('/selfsubjectaccessreviews')) return data({ status: { allowed: reserve } });
    if (url.includes('/serviceconsumers?')) {
      if (consumers !== 200) return Response.json({ error: 'serviceconsumers is forbidden for example-staff' }, { status: consumers });
      return data({ items: FIXTURE_CONSUMER_PROJECTS.map(consumer) });
    }
    if (url.includes('/machineallocations?')) return data({ items: FIXTURE_ALLOCATIONS });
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

// The host's project-scoped mount: the project comes from an ancestor route, the page's own path below the slug.
function renderPage(entry: string) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[entry]}>
        <Routes>
          <Route path="/customers/projects/:projectName/plugins/:slug/*">
            <Route index element={<ProjectMachines />} />
            <Route path=":namespace/:machineName" element={<ProjectMachineDetail />} />
          </Route>
        </Routes>
        <Where />
      </MemoryRouter>
    </QueryClientProvider>
  );
}

const machineReads = () => fetcher.mock.calls.map(([url]) => String(url)).filter((url) => /\/machines\?/.test(url));

beforeEach(() => {
  fetcher.mockReset();
  vi.stubGlobal('fetch', fetcher);
  respond();
});
afterEach(() => vi.unstubAllGlobals());

describe('ProjectMachines', () => {
  it("shows the route's project alone, without the provider pages' navigation, and reads only its Machines", async () => {
    renderPage(page('example-project-alpha'));
    const view = await screen.findByTestId('fleet-plugin-project-view');
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('Machines');
    const table = within(view).getByTestId('fleet-plugin-machine-table');
    await waitFor(() => expect(within(table).getAllByTestId('fleet-plugin-machine-link').map((l) => l.textContent)).toEqual(['batch-01', 'old-01', 'reserved-02', 'reserved-05', 'web-01']));
    // Machine, State, Server and Age: no offering or profile on the project's page.
    expect(within(table).getAllByRole('columnheader').map((h) => h.textContent?.trim())).toEqual(['Machine', 'State', 'Server', 'Age'].map((name) => expect.stringMatching(new RegExp(`^${name}`))));
    expect(view).not.toHaveTextContent(/Example DC1 metal|general-purpose-24c-128g/);
    // The host shows the project: no tabs, crumbs, project title, customer-page link or project filter.
    expect(screen.queryByRole('tablist')).toBeNull();
    expect(screen.queryByRole('navigation', { name: 'Breadcrumb' })).toBeNull();
    expect(screen.queryByTestId('fleet-plugin-project-portal')).toBeNull();
    expect(within(view).queryByRole('heading', { level: 2 })).toBeNull();
    expect(within(view).queryByRole('combobox', { name: 'Project' })).toBeNull();
    // The Machines table is the page: no Offerings table above it.
    expect(within(view).queryByTestId('fleet-plugin-project-offerings')).toBeNull();
    expect(within(view).queryByRole('table', { name: 'Offerings' })).toBeNull();
    expect(within(view).queryByRole('heading', { level: 3 })).toBeNull();
    expect(machineReads()).toHaveLength(1);
    expect(machineReads()[0]).toContain('/projects/example-project-alpha/control-plane/');
    // The reservation permission is a SelfSubjectAccessReview POST, not a write.
    for (const [url, init] of fetcher.mock.calls) if (!String(url).includes('selfsubjectaccessreviews')) expect(init?.method ?? 'GET').toBe('GET');
  });

  it("links Machines to their detail on the project's page, and servers to the Bare Metal section", async () => {
    renderPage(page('example-project-alpha'));
    const view = await screen.findByTestId('fleet-plugin-project-view');
    const table = within(view).getByTestId('fleet-plugin-machine-table');
    await waitFor(() => expect(within(table).getByRole('link', { name: 'web-01' })).toHaveAttribute('href', `${page('example-project-alpha')}/default/web-01`));
    const web = within(table).getByRole('link', { name: 'web-01' }).closest('tr')!;
    await waitFor(() => expect(within(web).getByRole('link', { name: 'Compute a01-01' })).toHaveAttribute('href', `${SECTION}/inventory?kind=Device&record=example-srv-a01-01&namespace=default`));

    fireEvent.click(within(table).getByRole('link', { name: 'web-01' }));
    await screen.findByTestId('fleet-plugin-project-machine-detail');
    expect(screen.getByTestId('location')).toHaveTextContent(`${page('example-project-alpha')}/default/web-01`);
  });

  it('says Bare Metal is not enabled for a project that is not a consumer, without reading Machines', async () => {
    renderPage(page('example-project-echo'));
    expect(await screen.findByTestId('fleet-plugin-project-not-consumer')).toHaveTextContent('Machines are not enabled for this project');
    expect(screen.queryByTestId('fleet-plugin-error')).toBeNull();
    expect(screen.queryByTestId('fleet-plugin-project-view')).toBeNull();
    expect(machineReads()).toEqual([]);
  });

  it("shows an unreadable project's Machines as Unreadable in the read-failure words, never the server's text", async () => {
    renderPage(page('example-project-delta'));
    const view = await screen.findByTestId('fleet-plugin-project-view');
    const state = await within(view).findByTestId('fleet-plugin-machine-state');
    expect(state).toHaveTextContent('Unreadable');
    expect(state).toHaveAccessibleName(/Permission denied \(403\)/);
    expect(document.body.textContent).not.toMatch(/forbidden/i);
  });

  it('shows a denied or failed consumer list in the read-failure words', async () => {
    respond({ consumers: 403 });
    const { unmount } = renderPage(page('example-project-alpha'));
    expect(await screen.findByTestId('fleet-plugin-restricted')).toHaveTextContent('Permission denied (403)');
    expect(document.body.textContent).not.toMatch(/forbidden/i);
    unmount();
    respond({ consumers: 500 });
    renderPage(page('example-project-alpha'));
    expect(await screen.findByTestId('fleet-plugin-error')).toHaveTextContent('Read failed (500)');
    expect(document.body.textContent).not.toMatch(/forbidden/i);
  });
});

describe('ProjectMachineDetail', () => {
  it('opens the Machine named by the route, in the route project, with crumbs back to its Machines', async () => {
    renderPage(`${page('example-project-alpha')}/default/web-01`);
    const detail = await screen.findByTestId('fleet-plugin-machine-detail');
    await waitFor(() => expect(within(detail).getByRole('heading', { level: 2 })).toHaveTextContent('web-01'));
    expect(await within(detail).findByTestId('fleet-plugin-machine-conditions')).toBeInTheDocument();
    const crumbs = within(detail).getByRole('navigation', { name: 'Breadcrumb' });
    expect(within(crumbs).getByRole('link', { name: 'Machines' })).toHaveAttribute('href', page('example-project-alpha'));
    expect(within(crumbs).getAllByRole('link')).toHaveLength(1);
    // The host already shows the project.
    expect(within(detail).queryByText('Project')).toBeNull();
    // The offering only inside the closed Conditions disclosure, not among the facts.
    expect(within(within(detail).getByTestId('fleet-plugin-machine-details')).getByRole('link', { name: 'Example DC1 metal' })).toHaveAttribute('href', `${SECTION}/offerings?offering=example-dc1-metal`);
    expect(within(detail).getByLabelText('Machine')).not.toHaveTextContent('Example DC1 metal');
    expect(screen.queryByRole('tablist')).toBeNull();
  });

  it("finds no Machine of the same name in another project", async () => {
    renderPage(`${page('example-project-bravo')}/default/web-01`);
    expect(await screen.findByText('Machine not found')).toBeInTheDocument();
  });

  it('says Bare Metal is not enabled, or the project is unreadable', async () => {
    const { unmount } = renderPage(`${page('example-project-echo')}/default/web-01`);
    expect(await screen.findByTestId('fleet-plugin-project-not-consumer')).toBeInTheDocument();
    unmount();
    renderPage(`${page('example-project-delta')}/default/any`);
    const detail = await screen.findByTestId('fleet-plugin-machine-detail');
    await waitFor(() => expect(within(detail).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Unreadable'));
    expect(document.body.textContent).not.toMatch(/forbidden/i);
  });
});

describe('Project page: Deliver a machine', () => {
  const BRAVO = 'example-project-bravo';
  const RESERVED = 'central-metal-reserved';
  const machineWrites = () => fetcher.mock.calls.filter(([url, init]) => init?.method === 'POST' && /\/machines$/.test(String(url)));

  /** Bravo's answers, with its Locations, its Machines and the offering's publication as given. */
  function respondBravo({ locations = ['example-location'], waiting = false }: { locations?: string[]; waiting?: boolean } = {}) {
    respond();
    const original = fetcher.getMockImplementation()!;
    fetcher.mockImplementation(async (input, init) => {
      const url = String(input);
      if (init?.method === 'POST' && url.endsWith(`/projects/${BRAVO}/control-plane/apis/metal.datumapis.com/v1alpha1/namespaces/default/machines`)) return Response.json({ data: JSON.parse(String(init.body)) });
      if (url.includes(`/projects/${BRAVO}/control-plane/apis/metal.datumapis.com/v1alpha1/machines?`)) {
        const extra = waiting ? [{ metadata: { name: 'example-waiting', namespace: 'default', creationTimestamp: '2026-12-04T00:00:00Z' }, spec: { machineClassRef: { name: RESERVED }, machineProfileRef: { name: 'general-purpose-24c-128g' }, locationRef: { name: 'example-location' } } }] : [];
        return Response.json({ data: { items: [...fixtureProjectMachines(BRAVO), ...extra] } });
      }
      if (url.endsWith(`/machineofferings/${RESERVED}`)) {
        const offering = FIXTURE_OFFERINGS.find((o) => o.metadata.name === RESERVED)!;
        return Response.json({ data: { ...offering, status: { reservations: [{ project: BRAVO, published: 'True', reason: 'Published' }] } } });
      }
      if (url.includes(`/projects/${BRAVO}/control-plane/apis/locations.miloapis.com/v1alpha1/locations?`)) {
        return Response.json({ data: { items: locations.map((name) => ({ metadata: { name, annotations: { 'kubernetes.io/display-name': `Display ${name}` } } })) } });
      }
      return original(input, init);
    });
  }

  const table = () => screen.findByTestId('fleet-plugin-machine-table');
  const serverRow = async (name: string) => (await within(await table()).findByText(name)).closest('tr') as HTMLElement;

  it('offers Deliver a machine on a reserved server with none, and creates it in the project', async () => {
    respondBravo();
    renderPage(page(BRAVO));
    const row = await serverRow('central1-baremetal-04');
    const action = await within(row).findByTestId('fleet-plugin-create-machine');
    expect(action).toHaveTextContent('Deliver a machine');
    // The Machine side is empty: the server's state is the row's one state.
    expect(within(row).queryByTestId('fleet-plugin-machine-link')).toBeNull();
    expect(within(row).getByTestId('fleet-plugin-capacity-state')).toHaveTextContent('Offered');
    expect(within(row).queryByTestId('fleet-plugin-machine-state')).toBeNull();
    // A server already bound has its Machine instead.
    const bound = await serverRow('central1-baremetal-02');
    expect(within(bound).getByRole('link', { name: 'app-01' })).toBeInTheDocument();
    expect(within(bound).queryByTestId('fleet-plugin-create-machine')).toBeNull();
    fireEvent.click(action);
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText('Deliver a machine to central1-baremetal-04')).toBeInTheDocument();
    const create = await within(dialog).findByRole('button', { name: 'Deliver' });
    await waitFor(() => expect(create).not.toBeDisabled());
    expect(within(dialog).queryByRole('combobox')).toBeNull();
    fireEvent.click(create);
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent(`Created Machine ${deliveredName(FIXTURE_CAPACITIES.find((c) => c.metadata.name === 'central1-baremetal-04')!.metadata, BRAVO)} for central1-baremetal-04 in Example Org / Bravo.`);
    expect(JSON.parse(String(machineWrites()[0][1]!.body))).toMatchObject({
      metadata: { name: deliveredName(FIXTURE_CAPACITIES.find((c) => c.metadata.name === 'central1-baremetal-04')!.metadata, BRAVO), namespace: 'default' },
      spec: { machineClassRef: { name: RESERVED }, machineProfileRef: { name: 'general-purpose-24c-128g' }, locationRef: { name: 'example-location' } },
    });
  });

  it('hides Deliver a machine while a Machine of the class waits in the project', async () => {
    respondBravo({ waiting: true });
    renderPage(page(BRAVO));
    const row = await serverRow('central1-baremetal-04');
    await waitFor(() => expect(machineReads().length).toBeGreaterThan(0));
    await screen.findByText('example-waiting');
    expect(within(row).queryByTestId('fleet-plugin-create-machine')).toBeNull();
  });

  it("creates the Machine in the server's Location with no Location choice, even when the project has several", async () => {
    respondBravo({ locations: ['example-location-2', 'example-location'] });
    renderPage(page(BRAVO));
    fireEvent.click(await within(await serverRow('central1-baremetal-04')).findByTestId('fleet-plugin-create-machine'));
    const dialog = await screen.findByRole('dialog');
    const create = await within(dialog).findByRole('button', { name: 'Deliver' });
    await waitFor(() => expect(create).not.toBeDisabled());
    expect(within(dialog).queryByRole('combobox')).toBeNull();
    fireEvent.click(create);
    await screen.findByTestId('fleet-plugin-result');
    expect(JSON.parse(String(machineWrites()[0][1]!.body)).spec.locationRef).toEqual({ name: 'example-location' });
  });

  it("says so, and creates nothing, when the project lacks the server's Location", async () => {
    respondBravo({ locations: ['example-location-2'] });
    renderPage(page(BRAVO));
    fireEvent.click(await within(await serverRow('central1-baremetal-04')).findByTestId('fleet-plugin-create-machine'));
    const dialog = await screen.findByRole('dialog');
    expect(await within(dialog).findByTestId('fleet-plugin-create-machine-failed')).toHaveTextContent('Example Org / Bravo has no Location example-location.');
    expect(within(dialog).getByRole('button', { name: 'Deliver' })).toBeDisabled();
    expect(machineWrites()).toHaveLength(0);
  });
});

describe('Project page: one row per Machine and server', () => {
  const BRAVO = 'example-project-bravo';
  const PAIR = 'example-pair-01';

  /** Bravo with a Machine of the reserved-only class bound to central1-baremetal-04, the server reserved for it. */
  function respondPair() {
    respond();
    const original = fetcher.getMockImplementation()!;
    fetcher.mockImplementation(async (input, init) => {
      const url = String(input);
      if (url.includes(`/projects/${BRAVO}/control-plane/apis/metal.datumapis.com/v1alpha1/machines?`)) {
        const bound = {
          metadata: { name: PAIR, namespace: 'default', creationTimestamp: '2026-12-04T00:00:00Z' },
          spec: { machineClassRef: { name: 'central-metal-reserved' }, machineProfileRef: { name: 'general-purpose-24c-128g' }, locationRef: { name: 'example-location' } },
          status: { conditions: [{ type: 'Bound', status: 'True', reason: 'MachineAllocationActive', message: 'Bound.', lastTransitionTime: '2026-12-04T00:00:05Z' }] },
        };
        return Response.json({ data: { items: [...fixtureProjectMachines(BRAVO), bound] } });
      }
      if (url.includes('/machineallocations?')) {
        const pair = {
          metadata: { name: `allocation-${PAIR}`, creationTimestamp: '2026-12-04T00:00:04Z' },
          spec: { consumerRef: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: BRAVO }, machineCapacityRef: { namespace: 'fleet-provider', name: 'central1-baremetal-04' }, deviceRef: { name: 'synthetic-device-central-04' }, machineRef: { namespace: 'default', name: PAIR } },
          status: { phase: 'Active' },
        };
        return Response.json({ data: { items: [...FIXTURE_ALLOCATIONS, pair] } });
      }
      return original(input, init);
    });
  }

  const rows = (table: HTMLElement) => within(table).getAllByRole('row').slice(1);

  it('shows a Machine and the reserved server it is bound to as one row, without Deliver a machine', async () => {
    respondPair();
    renderPage(page(BRAVO));
    const table = await screen.findByTestId('fleet-plugin-machine-table');
    const pair = (await within(table).findByRole('link', { name: PAIR })).closest('tr')!;
    await waitFor(() => expect(pair).toHaveTextContent('central1-baremetal-04'));
    expect(within(table).getAllByText('central1-baremetal-04')).toHaveLength(1);
    expect(within(pair).getAllByTestId('fleet-plugin-machine-state')).toHaveLength(1);
    expect(within(pair).queryByTestId('fleet-plugin-capacity-state')).toBeNull();
    expect(within(table).queryByTestId('fleet-plugin-create-machine')).toBeNull();
  });

  it('searches and filters the merged rows: a server without a Machine by its name and its capacity state', async () => {
    renderPage(page(BRAVO));
    const table = await screen.findByTestId('fleet-plugin-machine-table');
    await within(table).findByTestId('fleet-plugin-create-machine');
    const search = screen.getByPlaceholderText('Search Machines');
    fireEvent.change(search, { target: { value: 'central1-baremetal-04' } });
    await waitFor(() => expect(rows(table)).toHaveLength(1));
    expect(within(rows(table)[0]).getByTestId('fleet-plugin-create-machine')).toBeInTheDocument();
    fireEvent.change(search, { target: { value: '' } });
    await waitFor(() => expect(rows(table).length).toBeGreaterThan(1));
    fireEvent.click(within(openSelect(screen.getByRole('combobox', { name: 'State' }))).getByRole('option', { name: 'Offered' }));
    await waitFor(() => expect(rows(table).every((row) => within(row).queryByTestId('fleet-plugin-capacity-state')?.textContent === 'Offered')).toBe(true));
    expect(rows(table).map((row) => row.querySelector('td:nth-child(3)')?.textContent)).toContain('central1-baremetal-04');
    expect(within(table).queryByTestId('fleet-plugin-machine-link')).toBeNull();
    // Server states are grouped apart from the Machines' own.
    expect(within(within(openSelect(screen.getByRole('combobox', { name: 'State' }))).getByRole('group')).getByRole('option', { name: 'Offered' })).toBeInTheDocument();
    closeSelect();
    // Machines still filter by their own state.
    fireEvent.click(within(openSelect(screen.getByRole('combobox', { name: 'State' }))).getByRole('option', { name: 'Ready' }));
    await waitFor(() => expect(within(table).getAllByTestId('fleet-plugin-machine-link').map((l) => l.textContent)).toEqual(['app-01']));
    expect(rows(table)).toHaveLength(1);
  });

  it('shows the server of a Machine its allocation names only by name', async () => {
    const ALPHA = 'example-project-alpha';
    respond();
    const original = fetcher.getMockImplementation()!;
    fetcher.mockImplementation(async (input, init) => {
      const url = String(input);
      // The allocation is pinned to an earlier Machine of the same name.
      if (url.includes(`/projects/${ALPHA}/control-plane/apis/metal.datumapis.com/v1alpha1/machines?`)) {
        return Response.json({ data: { items: fixtureProjectMachines(ALPHA).map((m) => (m.metadata.name === 'web-01' ? { ...m, metadata: { ...m.metadata, uid: 'example-uid-new' } } : m)) } });
      }
      if (url.includes('/machineallocations?')) {
        return Response.json({ data: { items: FIXTURE_ALLOCATIONS.map((a) => (a.spec.machineRef.name === 'web-01' ? { ...a, metadata: { ...a.metadata, labels: { ...a.metadata.labels, 'fleet.datumapis.com/machine-uid': 'example-uid-old' } } } : a)) } });
      }
      return original(input, init);
    });
    renderPage(page(ALPHA));
    const table = await screen.findByTestId('fleet-plugin-machine-table');
    const web = (await within(table).findByRole('link', { name: 'web-01' })).closest('tr')!;
    await waitFor(() => expect(within(web).getByRole('link', { name: 'Compute a01-01' })).toBeInTheDocument());
    expect(within(table).getAllByText('Compute a01-01')).toHaveLength(1);
    fireEvent.change(screen.getByPlaceholderText('Search Machines'), { target: { value: 'Compute a01-01' } });
    await waitFor(() => expect(rows(table)).toHaveLength(1));
  });

  it('shows a project with nothing listed as loading or unreadable while its allocations are', async () => {
    const CHARLIE = 'example-project-charlie';
    let allocations: 'pending' | 'denied' = 'pending';
    respond();
    const original = fetcher.getMockImplementation()!;
    fetcher.mockImplementation(async (input, init) => {
      const url = String(input);
      if (url.includes(`/projects/${CHARLIE}/control-plane/apis/metal.datumapis.com/v1alpha1/machines?`)) return Response.json({ data: { items: [] } });
      if (url.includes('/machineallocations?')) {
        if (allocations === 'pending') return new Promise<Response>(() => {});
        return Response.json({ error: 'machineallocations is forbidden for example-staff' }, { status: 403 });
      }
      return original(input, init);
    });
    const { unmount } = renderPage(page(CHARLIE));
    const view = await screen.findByTestId('fleet-plugin-project-view');
    expect(await within(view).findByTestId('fleet-plugin-loading')).toBeInTheDocument();
    expect(view).not.toHaveTextContent('No Machines');
    unmount();
    allocations = 'denied';
    renderPage(page(CHARLIE));
    const denied = await screen.findByTestId('fleet-plugin-project-view');
    expect(await within(denied).findByTestId('fleet-plugin-restricted')).toHaveTextContent('Permission denied (403)');
    expect(denied).not.toHaveTextContent('No Machines');
    expect(document.body.textContent).not.toMatch(/forbidden/i);
  });
});

describe('Project page and Machine page: the Servers table\'s row menu', () => {
  const BRAVO = 'example-project-bravo';
  const ALPHA = 'example-project-alpha';
  const patches = () => fetcher.mock.calls.filter(([, init]) => init?.method === 'PATCH');
  const allocationReads = () => fetcher.mock.calls.filter(([url, init]) => (init?.method ?? 'GET') === 'GET' && String(url).includes('/machineallocations?')).length;

  /** The project's answers, with each capacity read and patched as the API answers it. */
  function respondWrites() {
    respond();
    const original = fetcher.getMockImplementation()!;
    fetcher.mockImplementation(async (input, init) => {
      const url = String(input);
      const one = url.match(/\/namespaces\/([^/]+)\/machinecapacities\/([^/?]+)$/);
      if (one) {
        const found = [...FIXTURE_CAPACITIES, ...FIXTURE_INVENTORY_CAPACITIES].find((c) => c.metadata.name === one[2] && c.metadata.namespace === one[1]);
        if (!found) return Response.json({ error: 'not found' }, { status: 404 });
        return Response.json({ data: init?.method === 'PATCH' ? { ...found, metadata: { ...found.metadata, resourceVersion: '2' } } : found });
      }
      return original(input, init);
    });
  }

  const table = () => screen.findByTestId('fleet-plugin-machine-table');
  const rowOf = async (text: string) => (await within(await table()).findByText(text)).closest('tr') as HTMLElement;
  const menuItems = async (trigger: HTMLElement) => {
    fireEvent.keyDown(trigger, { key: 'Enter' });
    const menu = await screen.findByRole('menu');
    const items = within(menu).getAllByRole('menuitem').map((item) => item.firstElementChild?.textContent);
    return { menu, items };
  };

  it('gives a row on a server the same menu as the Servers table, without Delete, and none to a Machine with no server', async () => {
    respondWrites();
    renderPage(page(BRAVO));
    // A reserved server with no Machine: the Servers table's entries for it.
    const held = await rowOf('central1-baremetal-04');
    const trigger = await within(held).findByRole('button', { name: 'Actions for central1-baremetal-04' });
    const { items, menu } = await menuItems(trigger);
    expect(items).toEqual(['Deliver a machine…', 'Edit reservation…', 'Release reservation…']);
    fireEvent.keyDown(menu, { key: 'Escape' });
    // A Machine and its server: the menu sits with the server.
    const bound = await rowOf('central1-baremetal-02');
    expect(within(bound).getByRole('button', { name: 'Actions for central1-baremetal-02' }).closest('td')).toHaveTextContent('central1-baremetal-02');
    // A Machine waiting for a server has none.
    await screen.findByText('db-01');
    const waiting = (await screen.findByRole('link', { name: 'db-01' })).closest('tr') as HTMLElement;
    expect(within(waiting).queryByTestId('fleet-plugin-row-menu')).toBeNull();
  });

  it('lists the reservation actions disabled with the reason to staff who may not reserve', async () => {
    respond({ reserve: false });
    renderPage(page(BRAVO));
    const held = await rowOf('central1-baremetal-04');
    const { menu } = await menuItems(await within(held).findByRole('button', { name: 'Actions for central1-baremetal-04' }));
    for (const name of [/^Edit reservation…/, /^Release reservation…/]) {
      const entry = within(menu).getByRole('menuitem', { name });
      await waitFor(() => expect(entry).toHaveTextContent(RESERVE_WORDS.permission.denied));
      expect(entry).toHaveAttribute('aria-disabled', 'true');
    }
    expect(within(menu).getByRole('menuitem', { name: /^Deliver a machine…/ })).not.toHaveAttribute('aria-disabled', 'true');
  });

  it('reads the project again after a write from its menu', async () => {
    respondWrites();
    renderPage(page(BRAVO));
    const held = await rowOf('central1-baremetal-04');
    await waitFor(() => expect(allocationReads()).toBeGreaterThan(0));
    const machinesBefore = machineReads().length;
    const allocationsBefore = allocationReads();
    const { menu } = await menuItems(await within(held).findByRole('button', { name: 'Actions for central1-baremetal-04' }));
    fireEvent.click(within(menu).getByRole('menuitem', { name: /^Release reservation…/ }));
    const dialog = await screen.findByRole('dialog');
    const release = await within(dialog).findByRole('button', { name: 'Release' });
    await waitFor(() => expect(release).not.toBeDisabled());
    fireEvent.click(release);
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent('Released the reservation of central1-baremetal-04.');
    // The same merge patch as the Servers tab writes.
    expect(JSON.parse(String(patches()[0][1]!.body))).toEqual({ metadata: { resourceVersion: '1' }, spec: { reservedFor: null, reservationReleasePolicy: 'Retain' } });
    await waitFor(() => expect(machineReads().length).toBeGreaterThan(machinesBefore));
    await waitFor(() => expect(allocationReads()).toBeGreaterThan(allocationsBefore));
  });

  it('puts the menu in the Machine page header when the Machine is on a server, and reads again after a write', async () => {
    respondWrites();
    const { unmount } = renderPage(`${page(ALPHA)}/default/batch-01`);
    const waiting = await screen.findByTestId('fleet-plugin-machine-detail');
    await waitFor(() => expect(within(waiting).getByTestId('fleet-plugin-machine-state')).toHaveTextContent(/Waiting/));
    expect(within(waiting).queryByTestId('fleet-plugin-machine-server-menu')).toBeNull();
    unmount();

    renderPage(`${page(BRAVO)}/default/reserved-01`);
    const detail = await screen.findByTestId('fleet-plugin-project-machine-detail');
    const header = await within(detail).findByTestId('fleet-plugin-machine-server-menu');
    expect(header.closest('.fleet-machines-title')).not.toBeNull();
    const { menu, items } = await menuItems(within(header).getByRole('button', { name: 'Actions for central1-baremetal-09' }));
    expect(items).toEqual(['Edit reservation…', 'Release reservation…']);
    await waitFor(() => expect(allocationReads()).toBeGreaterThan(0));
    const machinesBefore = machineReads().length;
    const allocationsBefore = allocationReads();
    fireEvent.click(within(menu).getByRole('menuitem', { name: /^Edit reservation…/ }));
    const dialog = await screen.findByRole('dialog');
    fireEvent.click(await within(dialog).findByRole('switch'));
    const save = await within(dialog).findByRole('button', { name: /^Save/ });
    await waitFor(() => expect(save).not.toBeDisabled());
    fireEvent.click(save);
    await screen.findByTestId('fleet-plugin-result');
    expect(patches()).toHaveLength(1);
    await waitFor(() => expect(machineReads().length).toBeGreaterThan(machinesBefore));
    await waitFor(() => expect(allocationReads()).toBeGreaterThan(allocationsBefore));
  });
});

describe('Server menu: only for a server the project holds', () => {
  const ALPHA = 'example-project-alpha';
  const BRAVO = 'example-project-bravo';
  const CHARLIE = 'example-project-charlie';
  const projectRef = (name: string) => ({ apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name });
  type Raw = (typeof FIXTURE_CAPACITIES)[number];

  /** The fixture answers, with capacities reserved as given and extra Machines and allocations. */
  function respondWith({ reserved = {}, machines = {}, allocations = [] }: { reserved?: Record<string, string>; machines?: Record<string, unknown[]>; allocations?: unknown[] }) {
    respond();
    const original = fetcher.getMockImplementation()!;
    const capacities = [...FIXTURE_CAPACITIES, ...FIXTURE_INVENTORY_CAPACITIES].map((c): Raw => (reserved[c.metadata.name] ? { ...c, spec: { ...c.spec, reservedFor: projectRef(reserved[c.metadata.name]) } } : c));
    fetcher.mockImplementation(async (input, init) => {
      const url = String(input);
      if (url.includes('/machinecapacities?')) return Response.json({ data: { items: capacities } });
      if (url.includes('/machineallocations?')) return Response.json({ data: { items: [...FIXTURE_ALLOCATIONS, ...allocations] } });
      const read = url.match(/\/projects\/([^/]+)\/control-plane\/apis\/metal\.datumapis\.com\/v1alpha1\/machines\?/);
      if (read && machines[read[1]]) return Response.json({ data: { items: [...fixtureProjectMachines(read[1]), ...machines[read[1]]] } });
      return original(input, init);
    });
  }

  const boundMachine = (name: string) => ({
    metadata: { name, namespace: 'default', creationTimestamp: '2026-12-04T00:00:00Z' },
    spec: { machineClassRef: { name: 'standard-metal' }, machineProfileRef: { name: 'general-purpose-24c-128g' }, locationRef: { name: 'example-location' } },
    status: { conditions: [{ type: 'Bound', status: 'True', reason: 'MachineAllocationActive', message: 'Bound.', lastTransitionTime: '2026-12-04T00:00:05Z' }] },
  });
  const activeAllocation = (machine: string, project: string, server: string) => ({
    metadata: { name: `allocation-${project}-${machine}`, creationTimestamp: '2026-12-04T00:00:04Z' },
    spec: { consumerRef: projectRef(project), machineCapacityRef: { namespace: 'fleet-provider', name: server }, deviceRef: { name: `synthetic-device-central-${server.slice(-2)}` }, machineRef: { namespace: 'default', name: machine } },
    status: { phase: 'Active' },
  });

  const table = () => screen.findByTestId('fleet-plugin-machine-table');
  const machineRow = async (name: string) => (await within(await table()).findByRole('link', { name })).closest('tr') as HTMLElement;
  const serverRow = async (name: string) => (await within(await table()).findByText(name)).closest('tr') as HTMLElement;
  const settled = () => waitFor(() => expect(fetcher.mock.calls.some(([url]) => String(url).includes('/machineallocations?'))).toBe(true));

  it("offers the reservation's menu on the holder's page only, never on the page of another project's Machine still bound to the server", async () => {
    // Bravo's app-01 keeps running on central1-baremetal-02, now reserved for Alpha.
    respondWith({ reserved: { 'central1-baremetal-02': ALPHA } });
    const bravo = renderPage(page(BRAVO));
    const app = await machineRow('app-01');
    await waitFor(() => expect(app).toHaveTextContent('central1-baremetal-02'));
    await settled();
    expect(within(app).queryByTestId('fleet-plugin-row-menu')).toBeNull();
    bravo.unmount();

    const detail = renderPage(`${page(BRAVO)}/default/app-01`);
    const machine = await screen.findByTestId('fleet-plugin-machine-detail');
    await waitFor(() => expect(machine).toHaveTextContent('central1-baremetal-02'));
    expect(within(machine).queryByTestId('fleet-plugin-machine-server-menu')).toBeNull();
    detail.unmount();

    renderPage(page(ALPHA));
    const held = await serverRow('central1-baremetal-02');
    expect(await within(held).findByRole('button', { name: 'Actions for central1-baremetal-02' })).toBeInTheDocument();
  });

  it('offers the menu of an unreserved server on its own Machine, on the row and the Machine page', async () => {
    respondWith({});
    renderPage(`${page(BRAVO)}/default/app-01`);
    const header = await screen.findByTestId('fleet-plugin-machine-server-menu');
    expect(within(header).getByRole('button', { name: 'Actions for central1-baremetal-02' })).toBeInTheDocument();
  });

  it('offers no menu while the Machine is deleted and its allocation Releasing, nor once it is Released or taken back', async () => {
    // Charlie holds central1-baremetal-01 now; reserved-04's Released allocation on it names no server for reserved-04.
    respondWith({ reserved: { 'central1-baremetal-01': CHARLIE } });
    const alpha = renderPage(page(ALPHA));
    const old = await machineRow('old-01');
    await waitFor(() => expect(old).toHaveTextContent('central1-baremetal-08'));
    await settled();
    expect(within(old).queryByTestId('fleet-plugin-row-menu')).toBeNull();
    alpha.unmount();

    const deleted = renderPage(`${page(ALPHA)}/default/old-01`);
    const detail = await screen.findByTestId('fleet-plugin-machine-detail');
    await waitFor(() => expect(within(detail).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Release not confirmed'));
    expect(within(detail).queryByTestId('fleet-plugin-machine-server-menu')).toBeNull();
    deleted.unmount();

    const charlie = renderPage(page(CHARLIE));
    // Taken back: reserved-03 on its Releasing allocation, reserved-04 on its Released one.
    // Both sit closed under Taken back; still rows like any other once opened.
    const takenBack = await screen.findByTestId('fleet-plugin-machine-taken-back-table');
    for (const name of ['reserved-03', 'reserved-04']) {
      const row = (await within(takenBack).findByRole('link', { name })).closest('tr') as HTMLElement;
      await waitFor(() => expect(within(row).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Taken back'));
      expect(within(row).queryByTestId('fleet-plugin-row-menu')).toBeNull();
    }
    // The server Charlie holds is its own row, with the menu.
    expect(await within(await serverRow('central1-baremetal-01')).findByRole('button', { name: 'Actions for central1-baremetal-01' })).toBeInTheDocument();
    charlie.unmount();

    for (const name of ['reserved-03', 'reserved-04']) {
      const page_ = renderPage(`${page(CHARLIE)}/default/${name}`);
      const taken = await screen.findByTestId('fleet-plugin-machine-detail');
      await waitFor(() => expect(within(taken).getByTestId('fleet-plugin-machine-state')).toHaveTextContent('Taken back'));
      expect(within(taken).queryByTestId('fleet-plugin-machine-server-menu')).toBeNull();
      page_.unmount();
    }
  });

  it('resolves Machines of the same name in two projects to their own servers and menus', async () => {
    respondWith({
      machines: { [ALPHA]: [boundMachine('twin-01')], [BRAVO]: [boundMachine('twin-01')] },
      allocations: [activeAllocation('twin-01', ALPHA, 'central1-baremetal-05'), activeAllocation('twin-01', BRAVO, 'central1-baremetal-07')],
    });
    for (const [project, own, other] of [[ALPHA, 'central1-baremetal-05', 'central1-baremetal-07'], [BRAVO, 'central1-baremetal-07', 'central1-baremetal-05']]) {
      const list = renderPage(page(project));
      const twin = await machineRow('twin-01');
      await waitFor(() => expect(twin).toHaveTextContent(own));
      expect(twin).not.toHaveTextContent(other);
      expect(await within(twin).findByRole('button', { name: `Actions for ${own}` })).toBeInTheDocument();
      list.unmount();
      const detail = renderPage(`${page(project)}/default/twin-01`);
      const header = await screen.findByTestId('fleet-plugin-machine-server-menu');
      expect(within(header).getByRole('button', { name: `Actions for ${own}` })).toBeInTheDocument();
      expect(screen.getByTestId('fleet-plugin-machine-detail')).not.toHaveTextContent(other);
      detail.unmount();
    }
  });
});
