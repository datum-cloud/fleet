import CapacityList from './capacity-list';
import * as api from '../lib/api';
import { ApiError } from '../lib/api';
import { FIXTURE_CAPACITIES } from '../lib/fixtures';
import { toMachineCapacity } from '../types';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { openSelect } from '../test/field-select';

vi.mock('../lib/api', async () => {
  const actual = await vi.importActual<typeof api>('../lib/api');
  return { ...actual, useMachineCapacities: vi.fn(), useMachineProfiles: vi.fn(), useMachineOfferings: vi.fn(), useDeleteMachineCapacity: vi.fn() };
});

const useCapacitiesMock = vi.mocked(api.useMachineCapacities);

const remove = vi.fn();

function mockDelete(hook: unknown, result: { error?: unknown } = {}) {
  vi.mocked(hook as () => unknown).mockReturnValue({
    mutate: remove,
    reset: vi.fn(),
    error: null,
    isPending: false,
    ...result,
  } as never);
}

async function confirmDelete(name: string, typed = name) {
  fireEvent.click(screen.getByRole('button', { name: `Delete ${name}` }));
  const form = await screen.findByTestId('fleet-plugin-delete-form');
  fireEvent.change(form.querySelector('input[name="confirm"]') as HTMLInputElement, {
    target: { value: typed },
  });
  fireEvent.click(screen.getByRole('button', { name: 'Delete' }));
  return form;
}


function mockResult(result: { data?: unknown; isLoading?: boolean; error?: unknown }) {
  useCapacitiesMock.mockReturnValue({
    data: undefined,
    isLoading: false,
    error: null,
    refetch: vi.fn(),
    ...result,
  } as never);
}

function renderPage(entry = '/plugins/metal-datumapis-com') {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[entry]}>
        <Routes>
          <Route path="/plugins/:slug" element={<CapacityList />} />
          <Route path="/plugins/:slug/inventory" element={<p>Inventory route</p>} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>
  );
}

function row(table: HTMLElement, name: string): HTMLElement {
  const tr = within(table).getByText(name).closest('tr');
  expect(tr).not.toBeNull();
  return tr as HTMLElement;
}

beforeEach(() => {
  useCapacitiesMock.mockReset();
  remove.mockReset();
  mockDelete(api.useDeleteMachineCapacity);
  vi.mocked(api.useMachineProfiles).mockReturnValue({ data: [{ name: 'p' }], error: null } as never);
  vi.mocked(api.useMachineOfferings).mockReturnValue({ data: undefined, error: new ApiError(403, 'forbidden') } as never);
});

describe('CapacityList', () => {
  it('heads the page with the tab row alone, the action at its end', () => {
    mockResult({ data: [] });
    renderPage();
    expect(screen.getByRole('heading', { level: 1, name: 'Bare Metal' })).toBeInTheDocument();
    expect(screen.queryByText(/Provider resources in/)).toBeNull();
    const row = screen.getByRole('tablist').parentElement!.parentElement!;
    expect(row).toHaveClass('fleet-tab-row');
    expect(within(row).getByRole('button', { name: 'Register capacity' })).toBeDisabled();
  });

  it('keeps Capacity active at the plugin root', () => {
    mockResult({ data: [] });
    renderPage();
    expect(screen.getByRole('tab', { name: /^Capacity/ })).toHaveAttribute('data-state', 'active');
  });

  it('counts each list on its tab, with ? for an unreadable one and none while loading', () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    renderPage();
    expect(screen.getByRole('tab', { name: /^Capacity/ })).toHaveTextContent('Capacity3');
    expect(screen.getByRole('tab', { name: /^Profiles/ })).toHaveTextContent('Profiles1');
    expect(screen.getByRole('tab', { name: /^Offerings/ })).toHaveTextContent('Offerings?');
    expect(screen.getByRole('tab', { name: /^Inventory/ })).toHaveTextContent(/^Inventory$/);
  });

  it('shows no capacity count while the list loads or after it fails', () => {
    mockResult({ isLoading: true });
    const { unmount } = renderPage();
    expect(screen.getByRole('tab', { name: /^Capacity/ })).toHaveTextContent(/^Capacity$/);
    unmount();
    mockResult({ error: new ApiError(403, 'forbidden') });
    renderPage();
    expect(screen.getByRole('tab', { name: /^Capacity/ })).toHaveTextContent('Capacity?');
  });

  it('shows search only for a list long enough to need it', () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    const { unmount } = renderPage();
    expect(screen.queryByPlaceholderText('Search machine capacity')).toBeNull();
    unmount();
    const many = Array.from({ length: 10 }, (_, i) => ({ ...toMachineCapacity(FIXTURE_CAPACITIES[0]), name: `capacity-${i}` }));
    mockResult({ data: many });
    renderPage();
    expect(screen.getByPlaceholderText('Search machine capacity')).toBeInTheDocument();
  });

  it('shows the loading state while fetching', () => {
    mockResult({ isLoading: true });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-loading')).toBeInTheDocument();
  });

  it('shows the restricted state on a 403', () => {
    mockResult({ error: new ApiError(403, 'forbidden') });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-restricted')).toBeInTheDocument();
  });

  it('shows a retryable error on other failures', () => {
    mockResult({ error: new ApiError(500, 'boom') });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-error')).toBeInTheDocument();
  });

  it('shows the empty state when there is no capacity', () => {
    mockResult({ data: [] });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-capacity-empty')).toBeInTheDocument();
  });

  it('lists the fixture capacity with one state word, its Device and policy', () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    renderPage();
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    expect(within(table).queryByText('Namespace')).toBeNull();
    expect(within(table).queryByText('fleet-provider')).toBeNull();
    // The Device names the row, so it has no column of its own.
    expect(within(table).getAllByRole('columnheader').map((th) => th.textContent).slice(0, 3)).toEqual(['Name', 'State', 'Reserved for']);

    const free = row(table, 'central1-baremetal-01');
    expect(within(free).getByLabelText('Available: Prepared True (SyntheticEvidence) · Healthy True (SyntheticEvidence) · Available True (SyntheticEvidence)')).not.toHaveAttribute('data-attention');
    expect(within(free).getByText('Enabled')).toBeInTheDocument();
    expect(within(free).queryByText('synthetic-device-central-01')).toBeNull();
    expect(within(free).queryByText(/^(Yes|No)$/)).toBeNull();

    const allocated = row(table, 'central1-baremetal-02');
    expect(within(allocated).getByLabelText(/^Allocated: .*Available False \(Allocated\)$/)).not.toHaveAttribute('data-attention');

    const enrolled = row(table, 'central1-baremetal-03');
    expect(within(enrolled).getByLabelText(/^Disabled: Prepared Unknown · Healthy Unknown · Available Unknown$/)).not.toHaveAttribute('data-attention');
    expect(within(enrolled).getAllByText('—').length).toBeGreaterThan(0); // nothing observed
  });

  it('colours only capacity that needs attention, and never reads unknown as available', () => {
    const base = toMachineCapacity(FIXTURE_CAPACITIES[0]);
    mockResult({ data: [
      { ...base, name: 'sick', healthy: { state: 'False', reason: 'BMCUnreachable' } },
      { ...base, name: 'unreported', prepared: { state: 'Unknown' } },
    ] });
    renderPage();
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    expect(within(row(table, 'sick')).getByLabelText(/^Unhealthy: .*Healthy False \(BMCUnreachable\)/)).toHaveAttribute('data-attention', 'conflict');
    const unknown = within(row(table, 'unreported')).getByLabelText(/^Unknown: Prepared Unknown/);
    expect(unknown).toHaveTextContent('?');
    expect(unknown).toHaveAttribute('data-attention', 'unavailable');
  });

  it('links the name of capacity in the inventory namespace to its Device record', () => {
    const base = toMachineCapacity(FIXTURE_CAPACITIES[0]);
    mockResult({ data: [base, { ...base, name: 'device-uid-1', namespace: 'default', device: 'server-a' }, { ...base, name: 'unbacked', device: undefined }] });
    renderPage();
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    expect(within(row(table, 'device-uid-1')).getByRole('link', { name: 'device-uid-1' })).toHaveAttribute('href', '/plugins/metal-datumapis-com/inventory?kind=Device&record=server-a&namespace=default');
    // Inventory holds only the default namespace, so other capacity is named, not linked.
    expect(within(row(table, 'central1-baremetal-01')).queryByRole('link')).toBeNull();
    expect(within(row(table, 'unbacked')).queryByRole('link')).toBeNull();
  });

  it('filters to the pool an offering links to', () => {
    const base = toMachineCapacity(FIXTURE_CAPACITIES[0]);
    mockResult({ data: [...FIXTURE_CAPACITIES.map(toMachineCapacity), { ...base, name: 'other-pool', pool: 'edge-metal' }, { ...base, name: 'other-namespace', namespace: 'default' }] });
    renderPage('/plugins/metal-datumapis-com?namespace=fleet-provider&pool=central-metal');
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    expect(within(table).getAllByRole('row')).toHaveLength(4);
    expect(within(table).queryByText('other-pool')).toBeNull();
    expect(within(table).queryByText('other-namespace')).toBeNull();
    expect(screen.getByTestId('fleet-plugin-capacity-filter')).toHaveTextContent('Pool central-metal');
    expect(screen.getByRole('tab', { name: /^Capacity/ })).toHaveTextContent('Capacity5');
    fireEvent.click(screen.getByRole('link', { name: 'Show all' }));
    expect(within(screen.getByTestId('fleet-plugin-capacity-table')).getAllByRole('row')).toHaveLength(6);
  });

  it('says a filtered pool is empty rather than that no capacity exists', () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    renderPage('/plugins/metal-datumapis-com?pool=missing');
    expect(screen.getByTestId('fleet-plugin-capacity-empty')).toHaveTextContent('No machine capacity in this pool');
  });

  it.each([
    { data: [] },
    { data: FIXTURE_CAPACITIES.map(toMachineCapacity) },
    { isLoading: true },
    { error: new ApiError(403, 'forbidden') },
    { error: new ApiError(503, 'unavailable') },
  ])('does not offer registration without a verified host session: %j', (result) => {
    mockResult(result);
    renderPage();
    // The trigger is disabled and opens nothing; the reason is its description.
    const trigger = screen.getByRole('button', { name: 'Register capacity' });
    expect(trigger).toBeDisabled();
    expect(trigger).toHaveAccessibleDescription('Registration unavailable: a verified staff session is required.');
    fireEvent.click(trigger);
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(screen.queryByRole('button', { name: /Create capacity|Register Disabled capacity/ })).toBeNull();
    expect(screen.queryByRole('checkbox', { name: /Offer for allocation/ })).toBeNull();
    expect(screen.queryByTestId('fleet-plugin-create-capacity-form')).toBeNull();
    expect(remove).not.toHaveBeenCalled();
  });

  it('deletes capacity once its name is typed', async () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    renderPage();
    const form = await confirmDelete('central1-baremetal-03');
    expect(within(form).getByText(/Deletion in fleet-provider is subject to server lifecycle fences/)).toBeInTheDocument();
    await waitFor(() => expect(remove).toHaveBeenCalled());
    expect(remove.mock.calls[0][0]).toMatchObject({
      name: 'central1-baremetal-03',
      namespace: 'fleet-provider',
    });
  });

  it('does not delete when the typed name is wrong', async () => {
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    renderPage();
    const form = await confirmDelete('central1-baremetal-03', 'central1-baremetal-0');
    expect(await within(form).findByText('Type central1-baremetal-03 to confirm.')).toBeInTheDocument();
    expect(remove).not.toHaveBeenCalled();
  });

  it('shows registration retention instead of an unsafe rollback action', () => {
    mockResult({ data: [{ ...toMachineCapacity(FIXTURE_CAPACITIES[0]), registrationProtected: true }] });
    renderPage();
    expect(screen.getByText('Retained registration')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: `Delete ${FIXTURE_CAPACITIES[0].metadata.name}` })).toBeNull();
  });

  it('shows a failed delete in the dialog', async () => {
    mockDelete(api.useDeleteMachineCapacity, { error: new ApiError(403, 'machinecapacities "x" is forbidden') });
    mockResult({ data: FIXTURE_CAPACITIES.map(toMachineCapacity) });
    renderPage();
    fireEvent.click(screen.getByRole('button', { name: 'Delete central1-baremetal-03' }));
    const form = await screen.findByTestId('fleet-plugin-delete-form');
    expect(within(form).getByText('machinecapacities "x" is forbidden')).toBeInTheDocument();
  });
});

describe('CapacityList names', () => {
  // Synthetic records: registered capacity named from a Device UID, an
  // importer-named Device with a display name, and a project in an organization.
  const UID = '0a1b2c3d-0000-4000-8000-000000000001';
  const CAPACITY = `device-${UID}`;
  const DEVICE = 'importer-0123456789abcdef0123';
  const PROJECT = 'project-abc12';
  const base = toMachineCapacity(FIXTURE_CAPACITIES[0]);
  const registered = { ...base, name: CAPACITY, namespace: 'default', device: DEVICE, deviceUID: UID, reservedFor: PROJECT };
  const filler = Array.from({ length: 10 }, (_, i) => ({ ...base, name: `example-capacity-${i}` }));
  const fetcher = vi.fn<typeof fetch>();

  const allocation = {
    metadata: { name: 'allocation-1', labels: { 'fleet.datumapis.com/device-uid': UID } },
    spec: { consumerRef: { kind: 'Project', name: PROJECT }, deviceRef: { name: DEVICE }, machineRef: { namespace: 'default', name: 'example-db' }, machineCapacityRef: { namespace: 'default', name: CAPACITY } },
    status: { phase: 'Active' },
  };

  const deviceRecord = (name: string, uid: string) => ({ metadata: { name, namespace: 'default', uid }, spec: { displayName: 'Example server 01', claimRef: { name: 'plan' }, identity: { model: 'example' } } });

  function respond({ devices = 'ok', allocations = [], extraDevices = [] }: { devices?: 'ok' | 'denied'; allocations?: unknown[]; extraDevices?: unknown[] } = {}) {
    fetcher.mockImplementation(async (input, init) => {
      const url = String(input);
      const data = (body: unknown) => Response.json({ data: body });
      if (init?.method === 'PATCH') return data({});
      if (url.includes('/devices?')) {
        if (devices === 'denied') return Response.json({ error: 'forbidden' }, { status: 403 });
        return data({ items: [deviceRecord(DEVICE, UID), ...extraDevices] });
      }
      if (url.includes('/machineallocations?')) return data({ items: allocations });
      if (url.includes('/serviceconsumers?')) {
        return data({ items: [{ metadata: { name: 'consumer', generation: 1 }, spec: { serviceRef: { name: 'metal' }, consumerProjectRef: { name: PROJECT } }, status: { phase: 'Active', observedGeneration: 1, conditions: [{ type: 'Ready', status: 'True', observedGeneration: 1 }, { type: 'Suspended', status: 'False', observedGeneration: 1 }] } }] });
      }
      if (url.endsWith(`/projects/${PROJECT}`)) return data({ metadata: { name: PROJECT, annotations: { 'kubernetes.io/display-name': 'Edge' } }, spec: { ownerRef: { kind: 'Organization', name: 'org-1' } } });
      if (url.endsWith('/organizations/org-1')) return data({ metadata: { name: 'org-1', annotations: { 'kubernetes.io/display-name': 'Example Org' } } });
      return Response.json({ error: 'not found' }, { status: 404 });
    });
  }

  beforeEach(() => {
    fetcher.mockReset();
    vi.stubGlobal('fetch', fetcher);
    respond();
  });
  afterEach(() => vi.unstubAllGlobals());

  it('names registered capacity by its Device and links it to the Device record', async () => {
    mockResult({ data: [registered] });
    renderPage();
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    const link = await within(table).findByRole('link', { name: 'Example server 01' });
    expect(link).toHaveAttribute('href', `/plugins/metal-datumapis-com/inventory?kind=Device&record=${DEVICE}&namespace=default`);
    expect(await within(table).findByText('Example Org / Edge')).toBeInTheDocument();
    expect(within(table).getByRole('link', { name: 'Example Org / Edge' })).toHaveAttribute('href', `/plugins/metal-datumapis-com/machines?project=${PROJECT}`);
    expect(within(table).queryByText(CAPACITY)).toBeNull();
    expect(within(table).queryByText(DEVICE)).toBeNull();
    expect(screen.getByRole('button', { name: 'Reserve Example server 01 for a project' })).toBeInTheDocument();
    // One Device list and one read each for the project and its organization.
    const reads = fetcher.mock.calls.map(([url]) => String(url));
    expect(reads.filter((url) => url.includes('/devices?'))).toHaveLength(1);
    expect(reads.filter((url) => url.endsWith(`/projects/${PROJECT}`))).toHaveLength(1);
  });

  it('names a bound Machine, with its project only when the reservation does not already say it', async () => {
    respond({ allocations: [allocation] });
    mockResult({ data: [{ ...registered, reservedFor: undefined }] });
    const { unmount } = renderPage();
    const machine = await screen.findByLabelText('example-db in Example Org / Edge');
    expect(machine).toHaveTextContent('example-db · Example Org / Edge');
    expect(within(machine).getByRole('link', { name: 'example-db' })).toHaveAttribute('href', `/plugins/metal-datumapis-com/machines?project=${PROJECT}&namespace=default&machine=example-db`);
    unmount();
    mockResult({ data: [registered] });
    renderPage();
    await screen.findByText('Example Org / Edge');
    expect(await screen.findByLabelText('example-db in Example Org / Edge')).toHaveTextContent(/^example-db$/);
  });

  it('keeps the resource name when the Device cannot be read', async () => {
    respond({ devices: 'denied' });
    mockResult({ data: [registered] });
    renderPage();
    await waitFor(() => expect(fetcher.mock.calls.some(([url]) => String(url).includes('/devices?'))).toBe(true));
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    expect(within(table).getByRole('link', { name: CAPACITY })).toBeInTheDocument();
  });

  it('titles the Reserve dialog by the label and writes resource names', async () => {
    mockResult({ data: [registered] });
    renderPage();
    fireEvent.click(await screen.findByRole('button', { name: 'Reserve Example server 01 for a project' }));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText('Reserve Example server 01')).toBeInTheDocument();
    const trigger = within(dialog).getByRole('combobox');
    await waitFor(() => expect(within(openSelect(trigger)).getByRole('option', { name: 'Example Org / Edge' })).toBeInTheDocument());
    fireEvent.click(screen.getByRole('option', { name: 'Example Org / Edge' }));
    fireEvent.click(within(dialog).getByRole('button', { name: 'Reserve' }));
    await waitFor(() => expect(fetcher.mock.calls.some(([, init]) => init?.method === 'PATCH')).toBe(true));
    const [url, init] = fetcher.mock.calls.find(([, init]) => init?.method === 'PATCH')!;
    expect(String(url)).toMatch(new RegExp(`/namespaces/default/machinecapacities/${CAPACITY}$`));
    expect(JSON.parse(String(init!.body))).toEqual({ spec: { reservedFor: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: PROJECT } } });
  });

  it('finds rows by the names they show', async () => {
    mockResult({ data: [registered, ...filler] });
    renderPage();
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    await within(table).findByText('Example Org / Edge');
    const search = screen.getByPlaceholderText('Search machine capacity');
    for (const term of ['Example Org', 'example server', CAPACITY, PROJECT]) {
      fireEvent.change(search, { target: { value: term } });
      await waitFor(() => expect(within(table).getAllByRole('row')).toHaveLength(2));
      expect(within(table).getByRole('link', { name: 'Example server 01' })).toBeInTheDocument();
    }
  });

  it('confirms deletion by the label and deletes by resource name', async () => {
    mockResult({ data: [registered] });
    renderPage();
    await screen.findByRole('link', { name: 'Example server 01' });
    const form = await confirmDelete('Example server 01');
    expect(screen.getByRole('dialog')).toHaveTextContent('Delete machine capacity Example server 01?');
    // The resource name appears once, as the record's identifier.
    expect(within(form).getByTestId('fleet-plugin-delete-identifier')).toHaveTextContent(new RegExp(`^${CAPACITY}$`));
    expect(form.textContent!.split(CAPACITY)).toHaveLength(2);
    await waitFor(() => expect(remove).toHaveBeenCalled());
    expect(remove.mock.calls[0][0]).toMatchObject({ name: CAPACITY, namespace: 'default' });
  });

  it('tells apart rows that share a label, and deletes the row that was clicked', async () => {
    // Two Devices with the same display name back two capacities.
    const UID2 = '0a1b2c3d-0000-4000-8000-000000000002';
    const CAPACITY2 = `device-${UID2}`;
    const DEVICE2 = 'importer-0123456789abcdef4567';
    respond({ extraDevices: [deviceRecord(DEVICE2, UID2)] });
    mockResult({ data: [registered, { ...registered, name: CAPACITY2, device: DEVICE2, deviceUID: UID2 }, { ...base, name: 'example-capacity-0' }] });
    renderPage();
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    const first = await within(table).findByRole('link', { name: `Example server 01 · ${CAPACITY}` });
    const second = within(table).getByRole('link', { name: `Example server 01 · ${CAPACITY2}` });
    expect(first).toHaveAttribute('href', `/plugins/metal-datumapis-com/inventory?kind=Device&record=${DEVICE}&namespace=default`);
    expect(second).toHaveAttribute('href', `/plugins/metal-datumapis-com/inventory?kind=Device&record=${DEVICE2}&namespace=default`);
    expect(screen.getByRole('button', { name: `Reserve Example server 01 · ${CAPACITY} for a project` })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: `Reserve Example server 01 · ${CAPACITY2} for a project` })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Delete Example server 01' })).toBeNull();
    // A label no other row shares stays alone.
    expect(screen.getByRole('button', { name: 'Delete example-capacity-0' })).toBeInTheDocument();

    const form = await confirmDelete(`Example server 01 · ${CAPACITY2}`, 'Example server 01');
    expect(screen.getByRole('dialog')).toHaveTextContent('Delete machine capacity Example server 01?');
    expect(within(form).getByTestId('fleet-plugin-delete-identifier')).toHaveTextContent(new RegExp(`^${CAPACITY2}$`));
    await waitFor(() => expect(remove).toHaveBeenCalledTimes(1));
    expect(remove.mock.calls[0][0]).toMatchObject({ name: CAPACITY2, namespace: 'default', device: DEVICE2 });
  });

  it('names capacity that records no Device incarnation by its own name', async () => {
    // The pinned row shows once the Device list has answered.
    mockResult({ data: [registered, { ...registered, name: 'example-capacity-01', deviceUID: undefined }] });
    renderPage();
    const table = screen.getByTestId('fleet-plugin-capacity-table');
    await within(table).findByRole('link', { name: 'Example server 01' });
    expect(within(table).getByRole('link', { name: 'example-capacity-01' })).toHaveAttribute('href', `/plugins/metal-datumapis-com/inventory?kind=Device&record=${DEVICE}&namespace=default`);
    expect(within(table).getAllByText('Example server 01')).toHaveLength(1);
  });
});
