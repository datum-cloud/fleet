import MachineOfferingList from './machine-offering-list';
import * as api from '../lib/api';
import { ApiError } from '../lib/api';
import { FIXTURE_ASSIGNMENTS, FIXTURE_CAPACITIES, FIXTURE_OFFERINGS, fixtureProfiles } from '../lib/fixtures';
import { chooseOption, openSelect, selectOptions } from '../test/field-select';
import { toMachineCapacity, toMachineOffering, toMachineProfile, toOfferingAssignment, type OfferingAssignment } from '../types';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

// Reads are mocked; writes go through the real mutations to a stubbed fetch,
// so each test sees the exact path, verb and body the API receives.
vi.mock('../lib/api', async () => {
  const actual = await vi.importActual<typeof api>('../lib/api');
  return {
    ...actual,
    useMachineOfferings: vi.fn(),
    useOfferingAssignments: vi.fn(),
    useMachineProfiles: vi.fn(),
    useMachineCapacities: vi.fn(),
  };
});

const PROVIDER_API = '/api/internal/apis/resourcemanager.miloapis.com/v1alpha1/projects/datum-cloud/control-plane/apis/provider.metal.datumapis.com/v1alpha1';
const PROJECT = 'project-abc12';
const OTHER = 'project-def34';
// The standard offering alone; the Machines tab's second offering is not needed here.
const OFFERINGS = FIXTURE_OFFERINGS.slice(0, 1).map(toMachineOffering);
const ASSIGNMENTS = FIXTURE_ASSIGNMENTS.map(toOfferingAssignment);
const CAPACITIES = FIXTURE_CAPACITIES.map(toMachineCapacity);
const PROFILES = [
  ...fixtureProfiles.list(),
  { metadata: { name: 'compute-32c-256g' }, spec: { cpu: { architecture: 'amd64', cores: 32 }, memory: { capacity: '256Gi' } } },
].map(toMachineProfile);

const fetcher = vi.fn<typeof fetch>();

function consumer(project: string) {
  return {
    metadata: { name: `consumer-${project}`, generation: 1 },
    spec: { serviceRef: { name: 'metal' }, consumerProjectRef: { name: project } },
    status: { phase: 'Active', observedGeneration: 1, conditions: [{ type: 'Ready', status: 'True', observedGeneration: 1 }, { type: 'Suspended', status: 'False', observedGeneration: 1 }] },
  };
}

// The assignments the API lists when an offering delete reads them fresh.
const LISTED = [
  FIXTURE_ASSIGNMENTS[0],
  { ...FIXTURE_ASSIGNMENTS[1], metadata: { ...FIXTURE_ASSIGNMENTS[1].metadata, name: `standard-metal.project.${PROJECT}` } },
  { ...FIXTURE_ASSIGNMENTS[0], metadata: { name: 'other-metal.all-consumers' }, spec: { ...FIXTURE_ASSIGNMENTS[0].spec, machineOfferingRef: { name: 'other-metal' } } },
];

function respond({ failDelete }: { failDelete?: string } = {}) {
  fetcher.mockImplementation(async (input, init) => {
    const url = String(input);
    const data = (body: unknown) => Response.json({ data: body });
    if (init?.method === 'DELETE' && failDelete && url.endsWith(`/${failDelete}`)) return Response.json({ error: 'deletion is forbidden' }, { status: 403 });
    if (init?.method && init.method !== 'GET') return data({});
    if (url.includes('/machineofferingassignments?')) return data({ items: LISTED });
    if (url.includes('/serviceconsumers?')) return data({ items: [consumer(PROJECT), consumer(OTHER)] });
    if (url.includes('/machineallocations?')) return data({ items: [] });
    if (url.endsWith(`/projects/${PROJECT}`)) return data({ metadata: { name: PROJECT, annotations: { 'kubernetes.io/display-name': 'Edge' } }, spec: { ownerRef: { kind: 'Organization', name: 'org-1' } } });
    if (url.endsWith('/organizations/org-1')) return data({ metadata: { name: 'org-1', annotations: { 'kubernetes.io/display-name': 'Example Org' } } });
    return Response.json({ error: 'forbidden' }, { status: 403 });
  });
}

function writes() {
  return fetcher.mock.calls
    .filter(([, init]) => init?.method && init.method !== 'GET')
    .map(([url, init]) => ({ method: init!.method, url: String(url), contentType: (init!.headers as Record<string, string>)['Content-Type'], body: init!.body ? JSON.parse(String(init!.body)) : undefined }));
}

async function written() {
  await waitFor(() => expect(writes()).toHaveLength(1));
  return writes()[0];
}

function mockQuery(hook: unknown, result: { data?: unknown; isLoading?: boolean; error?: unknown }) {
  vi.mocked(hook as () => unknown).mockReturnValue({ data: undefined, isLoading: false, error: null, refetch: vi.fn(), ...result } as never);
}

function renderPage(entry = '/plugins/metal-datumapis-com/offerings') {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[entry]}>
        <Routes>
          <Route path="/plugins/:slug/offerings" element={<MachineOfferingList />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>
  );
}

const projectAssignment: OfferingAssignment = {
  ...ASSIGNMENTS[1],
  name: `standard-metal.project.${PROJECT}`,
  audience: { kind: 'project', project: PROJECT },
};

function offeringRow(label = 'Standard metal') {
  return within(screen.getByTestId('fleet-plugin-offering-table')).getByText(label).closest('tr') as HTMLElement;
}

/** Opens the Access grants tab when another tab is showing. */
function showGrants() {
  const panel = screen.getByTestId('fleet-plugin-assignments').closest('section[data-tab]');
  if (panel?.hasAttribute('hidden')) fireEvent.click(within(screen.getByRole('tablist', { name: 'Offerings views' })).getByRole('tab', { name: /^Access grants/ }));
}

function assignmentRow(audience: string) {
  showGrants();
  return within(screen.getByTestId('fleet-plugin-assignment-table')).getByText(audience).closest('tr') as HTMLElement;
}

beforeEach(() => {
  fetcher.mockReset();
  vi.stubGlobal('fetch', fetcher);
  respond();
  mockQuery(api.useMachineOfferings, { data: OFFERINGS });
  mockQuery(api.useOfferingAssignments, { data: [ASSIGNMENTS[0], projectAssignment] });
  mockQuery(api.useMachineCapacities, { data: CAPACITIES });
  mockQuery(api.useMachineProfiles, { data: PROFILES });
});
afterEach(() => vi.unstubAllGlobals());

describe('MachineOfferingList', () => {
  it('heads the page "Offerings", with its create action beside it and no plugin tabs', () => {
    renderPage();
    const heading = screen.getByRole('heading', { level: 1, name: 'Offerings' });
    expect(within(heading.closest('.fleet-page-head') as HTMLElement).getByRole('button', { name: /offering/i })).toBeInTheDocument();
    expect(screen.queryByTestId('fleet-plugin-more')).toBeNull();
  });

  it('shows the restricted state on a 403', () => {
    mockQuery(api.useMachineOfferings, { error: new ApiError(403, 'forbidden') });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-restricted')).toBeInTheDocument();
  });

  it('shows the empty state when there are no offerings', () => {
    mockQuery(api.useMachineOfferings, { data: [] });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-offering-empty')).toBeInTheDocument();
  });

  it('lists offerings by display name with capacity, profiles and access', async () => {
    renderPage();
    await screen.findByRole('link', { name: /^central-metal: 2 free/ });
    const tr = offeringRow();
    expect(within(tr).getByText('general-purpose-24c-128g')).toBeInTheDocument();
    expect(within(tr).getByText('Power on/off')).toBeInTheDocument();
    expect(within(tr).queryByText('standard-metal')).toBeNull();
    // A reserved server is free only for its project, so it is counted apart, never as free.
    const pool = within(tr).getByRole('link', { name: 'central-metal: 2 free, 1 reserved for one project, of 14 in central-metal (fleet-provider)' });
    expect(pool).toHaveTextContent('central-metal · 2 free · 1 reserved of 14');
    expect(pool).toHaveAttribute('href', '/plugins/metal-datumapis-com?namespace=fleet-provider&pool=central-metal');
  });

  it('counts only servers whose hardware fits a profile the offering allows', async () => {
    const big = { ...PROFILES[1], name: 'compute-32c-256g' };
    mockQuery(api.useMachineOfferings, { data: [{ ...OFFERINGS[0], allowedProfiles: ['compute-32c-256g'] }] });
    mockQuery(api.useMachineProfiles, { data: [big] });
    renderPage();
    expect(await within(offeringRow()).findByRole('link', { name: /^central-metal: 0 free/ })).toHaveTextContent('central-metal · 0 free of 14');
  });

  it('reads ? free with the reason when allocations cannot be read, never counting servers free', async () => {
    respond();
    const base = fetcher.getMockImplementation()!;
    fetcher.mockImplementation(async (input, init) => (String(input).includes('/machineallocations?') ? Response.json({ error: 'forbidden' }, { status: 403 }) : base(input, init)));
    renderPage();
    const pool = await screen.findByRole('link', { name: /^central-metal: Free servers cannot be counted: allocations could not be read \(Permission denied \(403\)\)/ });
    expect(pool).toHaveTextContent('central-metal · ? free · 1 reserved of 14');
  });

  it('counts only the servers an offering selector selects, beyond the pool label', async () => {
    const narrow = { ...OFFERINGS[0], selector: { matchLabels: { 'fleet.datumapis.com/capacity-pool': 'central-metal', rack: 'r1' } } };
    mockQuery(api.useMachineOfferings, { data: [narrow] });
    mockQuery(api.useMachineCapacities, { data: CAPACITIES.map((c) => (c.name === 'central1-baremetal-01' ? { ...c, labels: { ...c.labels, rack: 'r1' } } : c)) });
    renderPage();
    expect(await within(offeringRow()).findByRole('link', { name: /^central-metal: 1 free, 0 reserved for one project, of 1 in central-metal that its selector selects/ })).toHaveTextContent('central-metal · 1 free of 1');
  });

  it('narrows to the offerings of one pool with ?pool=, and says when none sells it', async () => {
    mockQuery(api.useMachineOfferings, { data: [OFFERINGS[0], { ...OFFERINGS[0], name: 'edge', label: 'Edge metal', capacityPool: 'edge-metal' }] });
    renderPage('/plugins/metal-datumapis-com/offerings?pool=edge-metal');
    expect(screen.getByTestId('fleet-plugin-offering-filter')).toHaveTextContent('Offerings for edge-metal');
    expect(screen.queryByText('Standard metal')).toBeNull();
    expect(screen.getAllByText('Edge metal').length).toBeGreaterThan(0);
  });

  it('reads ? for pool counts when capacity cannot be read, never 0', () => {
    mockQuery(api.useMachineCapacities, { error: new ApiError(403, 'forbidden') });
    renderPage();
    const pool = screen.getByRole('link', { name: /^central-metal: Capacity in fleet-provider could not be read/ });
    expect(within(pool).getByText('?')).toHaveAttribute('data-attention', 'unavailable');
  });

  it("lists assignments: who has the offering, its profiles, state and status", async () => {
    renderPage();
    const all = assignmentRow('All consumer projects');
    expect(within(all).getByText('Standard metal')).toBeInTheDocument();
    expect(within(all).getByText('All')).toBeInTheDocument();
    expect(within(all).getByText('Published to 4 projects')).toBeInTheDocument();
    // The state staff set sits apart from the status Fleet reports.
    expect(screen.getByRole('columnheader', { name: 'State' })).toBeInTheDocument();
    expect(within(all).getByText('Active')).toBeInTheDocument();

    const project = assignmentRow(await screen.findByText('Example Org / Edge').then((el) => el.textContent!));
    expect(within(project).getByText('general-purpose-24c-128g')).toBeInTheDocument();
    expect(within(project).getAllByText('Suspended')).toHaveLength(2);
    expect(within(project).queryByText('Revoked')).toBeNull();
    expect(within(project).queryByText(PROJECT)).toBeNull();
    expect(within(project).getByRole('button', { name: 'Resume Standard metal · Example Org / Edge' })).toBeInTheDocument();
  });

  it('opens the status reason from the badge, by click or keyboard', async () => {
    renderPage();
    const badge = within(assignmentRow('All consumer projects')).getByRole('button', { name: /^Published to 4 projects: / });
    fireEvent.click(badge);
    const popover = await screen.findByTestId('fleet-plugin-assignment-status-popover');
    expect(popover).toHaveTextContent('Live in 4 projects.');
    // The condition as Fleet wrote it comes last, folded behind a closed Details.
    expect(popover).toHaveTextContent(/Published True \(Published\)$/);
    expect(popover.querySelector('details')).not.toHaveAttribute('open');
    expect(within(popover).getByText('Details').tagName).toBe('SUMMARY');
  });

  it('reads an assignment naming unsupported profiles as published, with a warning naming them', async () => {
    const partial = { ...ASSIGNMENTS[0], accepted: { state: 'False' as const, reason: 'ProfileNotOffered', message: 'The offering does not support: gpu-8x. Those profiles grant nothing.' } };
    mockQuery(api.useOfferingAssignments, { data: [partial] });
    renderPage();
    const badge = within(assignmentRow('All consumer projects')).getByRole('button', { name: /^Published to 4 projects: .*Not offered, so they grant nothing: gpu-8x\.$/ });
    expect(badge).toHaveAttribute('data-unsupported', 'gpu-8x');
  });

  it('shows the restricted state for assignments alone when they cannot be read', () => {
    mockQuery(api.useOfferingAssignments, { error: new ApiError(403, 'forbidden') });
    renderPage();
    const section = screen.getByTestId('fleet-plugin-assignments');
    expect(within(section).getByTestId('fleet-plugin-restricted')).toBeInTheDocument();
    expect(screen.getByTestId('fleet-plugin-offering-table')).toBeInTheDocument();
  });

  it('creates an offering from the chosen profiles and pool', async () => {
    mockQuery(api.useMachineOfferings, { data: [] });
    renderPage();
    // Counted once the allocations answer: never free while they are unread.
    await waitFor(() => expect(fetcher.mock.calls.some(([url]) => String(url).includes('/machineallocations?'))).toBe(true));
    await new Promise((resolve) => setTimeout(resolve, 0));
    fireEvent.click(screen.getByRole('button', { name: /Create offering/ }));
    const form = await screen.findByTestId('fleet-plugin-offering-form');
    fireEvent.change(form.querySelector('input[name="name"]') as HTMLInputElement, { target: { value: 'compute-metal' } });
    fireEvent.change(form.querySelector('input[name="displayName"]') as HTMLInputElement, { target: { value: 'Compute metal' } });
    fireEvent.click(within(form).getByText('compute-32c-256g'));
    expect(selectOptions(within(form).getByRole('combobox')).map((option) => option.text)).toEqual(['central-metal · 2 free · 1 reserved of 14', 'edge-metal · 2 free · 1 reserved of 3']);
    chooseOption(within(form).getByRole('combobox'), 'central-metal · 2 free · 1 reserved of 14');
    fireEvent.click(screen.getByRole('button', { name: 'Create' }));

    expect(await written()).toEqual({
      method: 'POST',
      url: `${PROVIDER_API}/machineofferings`,
      contentType: 'application/json',
      body: {
        apiVersion: 'provider.metal.datumapis.com/v1alpha1',
        kind: 'MachineOffering',
        metadata: { name: 'compute-metal', annotations: { 'kubernetes.io/display-name': 'Compute metal' } },
        spec: {
          profilePolicy: { allowedProfiles: [{ name: 'compute-32c-256g' }], customProfiles: { enabled: false } },
          access: { consoleModes: [], powerControl: true },
          capacity: { machineCapacities: { namespace: 'fleet-provider', selector: { matchLabels: { 'fleet.datumapis.com/capacity-pool': 'central-metal' } } } },
        },
      },
    });
  });

  it('requires a profile and a pool', async () => {
    mockQuery(api.useMachineOfferings, { data: [] });
    renderPage();
    fireEvent.click(screen.getByRole('button', { name: /Create offering/ }));
    const form = await screen.findByTestId('fleet-plugin-offering-form');
    fireEvent.change(form.querySelector('input[name="name"]') as HTMLInputElement, { target: { value: 'c' } });
    fireEvent.click(screen.getByRole('button', { name: 'Create' }));
    expect(await within(form).findByText('Choose at least one hardware profile.')).toBeInTheDocument();
    expect(within(form).getByText('Choose a pool.')).toBeInTheDocument();
    expect(writes()).toEqual([]);
  });

  it('clears each error as its field is fixed, without submitting again', async () => {
    mockQuery(api.useMachineOfferings, { data: [] });
    renderPage();
    fireEvent.click(screen.getByRole('button', { name: /Create offering/ }));
    const form = await screen.findByTestId('fleet-plugin-offering-form');
    fireEvent.click(screen.getByRole('button', { name: 'Create' }));
    expect(await within(form).findByText('Name is required.')).toBeInTheDocument();
    expect(within(form).getByText('Choose at least one hardware profile.')).toBeInTheDocument();
    fireEvent.input(form.querySelector('input[name="name"]') as HTMLInputElement, { target: { value: 'compute-metal' } });
    await waitFor(() => expect(within(form).queryByText('Name is required.')).toBeNull());
    expect(within(form).getByText('Choose at least one hardware profile.')).toBeInTheDocument();
    fireEvent.click(within(form).getByText('compute-32c-256g'));
    await waitFor(() => expect(within(form).queryByText('Choose at least one hardware profile.')).toBeNull());
    chooseOption(within(form).getByRole('combobox'), 'central-metal · 2 free · 1 reserved of 14');
    await waitFor(() => expect(within(form).queryByText('Choose a pool.')).toBeNull());
    expect(writes()).toEqual([]);
  });

  it('lists projects in the Assign dialog only once their labels answer', async () => {
    let answer: () => void = () => {};
    const label = new Promise<void>((resolve) => (answer = resolve));
    const respondNow = fetcher.getMockImplementation()!;
    fetcher.mockImplementation(async (input, init) => {
      if (String(input).endsWith(`/projects/${PROJECT}`)) await label;
      return respondNow(input, init);
    });
    mockQuery(api.useOfferingAssignments, { data: [ASSIGNMENTS[0]] });
    renderPage();
    fireEvent.click(within(offeringRow()).getByRole('button', { name: 'Grant access to Standard metal' }));
    const form = await screen.findByTestId('fleet-plugin-assignment-form');
    const [audience] = within(form).getAllByRole('combobox');
    await waitFor(() => expect(fetcher.mock.calls.some(([url]) => String(url).endsWith(`/projects/${PROJECT}`))).toBe(true));
    expect(audience).toHaveTextContent('Loading…');
    expect(within(openSelect(audience)).queryAllByRole('option').map((o) => o.textContent)).not.toContain(PROJECT);
    fireEvent.keyDown(screen.getByRole('listbox'), { key: 'Escape' });
    answer();
    await waitFor(() => expect(audience).toHaveTextContent('Choose who gets it'));
    expect(within(openSelect(audience)).getAllByRole('option').map((o) => o.textContent)).toEqual(['Example Org / Edge', OTHER]);
  });

  it('edits an offering in place at the version it read', async () => {
    renderPage();
    fireEvent.click(within(offeringRow()).getByRole('button', { name: 'Edit Standard metal' }));
    const form = await screen.findByTestId('fleet-plugin-offering-form');
    expect(form.querySelector('input[name="name"]')).toBeNull();
    expect(form.querySelector<HTMLInputElement>('input[name="displayName"]')!.value).toBe('Standard metal');
    fireEvent.click(within(form).getByText('compute-32c-256g'));
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));

    expect(await written()).toEqual({
      method: 'PATCH',
      url: `${PROVIDER_API}/machineofferings/standard-metal`,
      contentType: 'application/merge-patch+json',
      body: {
        metadata: { resourceVersion: '1' },
        spec: {
          profilePolicy: { allowedProfiles: [{ name: 'compute-32c-256g' }, { name: 'general-purpose-24c-128g' }] },
          access: { powerControl: true },
        },
      },
    });
  });

  async function deleteOffering() {
    fireEvent.click(screen.getByRole('button', { name: 'Delete Standard metal' }));
    const form = await screen.findByTestId('fleet-plugin-delete-form');
    fireEvent.change(form.querySelector('input[name="confirm"]') as HTMLInputElement, { target: { value: 'Standard metal' } });
    fireEvent.click(screen.getByRole('button', { name: 'Delete' }));
    return form;
  }

  it('deletes an offering after its assignments, read fresh, once its label is typed', async () => {
    renderPage();
    const form = await deleteOffering();
    expect(within(form).getByTestId('fleet-plugin-delete-identifier')).toHaveTextContent('standard-metal');
    expect(within(form).getByTestId('fleet-plugin-delete-warning')).toHaveTextContent(/^With 2 access grants$/);
    await waitFor(() => expect(writes()).toHaveLength(3));
    expect(writes().map((w) => `${w.method} ${w.url.slice(PROVIDER_API.length)}`)).toEqual([
      'DELETE /machineofferingassignments/standard-metal.all-consumers',
      `DELETE /machineofferingassignments/standard-metal.project.${PROJECT}`,
      'DELETE /machineofferings/standard-metal',
    ]);
    await waitFor(() => expect(screen.queryByTestId('fleet-plugin-delete-form')).toBeNull());
  });

  it('keeps the offering, and the dialog open with the error, when an assignment delete fails', async () => {
    respond({ failDelete: 'standard-metal.all-consumers' });
    renderPage();
    const form = await deleteOffering();
    expect(await within(form).findByText('Permission denied (403)')).toBeInTheDocument();
    expect(within(form).queryByText('deletion is forbidden')).toBeNull();
    expect(writes().map((w) => w.url.slice(PROVIDER_API.length))).toEqual(['/machineofferingassignments/standard-metal.all-consumers']);
    expect(screen.getByTestId('fleet-plugin-delete-form')).toBeInTheDocument();
  });

  it('lists and deletes an assignment whose offering is gone, even with no offerings', async () => {
    const orphan = toOfferingAssignment({
      metadata: { name: 'gone-metal.all-consumers', generation: 1 },
      spec: { machineOfferingRef: { name: 'gone-metal' }, audience: { entitledProjects: { enabled: true } }, state: 'Active' },
      status: {
        observedGeneration: 1,
        conditions: [{ type: 'Accepted', status: 'False', reason: 'OfferingNotFound', message: 'The provider has no MachineOffering "gone-metal".' }],
      },
    });
    mockQuery(api.useMachineOfferings, { data: [] });
    mockQuery(api.useOfferingAssignments, { data: [orphan] });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-offering-empty')).toBeInTheDocument();
    const row = assignmentRow('gone-metal');
    expect(within(row).getByLabelText('Not published: offering missing: The provider has no MachineOffering "gone-metal".')).toBeInTheDocument();
    fireEvent.click(within(row).getByRole('button', { name: 'Delete gone-metal · All consumer projects' }));
    const form = await screen.findByTestId('fleet-plugin-delete-form');
    expect(within(form).queryByTestId('fleet-plugin-delete-warning')).toBeNull();
    fireEvent.change(form.querySelector('input[name="confirm"]') as HTMLInputElement, { target: { value: 'gone-metal.all-consumers' } });
    fireEvent.click(screen.getByRole('button', { name: 'Delete' }));
    expect(await written()).toMatchObject({ method: 'DELETE', url: `${PROVIDER_API}/machineofferingassignments/gone-metal.all-consumers` });
  });

  it('lists assignments when offerings cannot be read', () => {
    mockQuery(api.useMachineOfferings, { error: new ApiError(403, 'forbidden') });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-restricted')).toBeInTheDocument();
    expect(assignmentRow('All consumer projects')).toHaveTextContent('standard-metal');
  });

  it('assigns an offering to a picked project with selected profiles', async () => {
    mockQuery(api.useOfferingAssignments, { data: [ASSIGNMENTS[0]] });
    renderPage();
    fireEvent.click(within(offeringRow()).getByRole('button', { name: 'Grant access to Standard metal' }));
    const form = await screen.findByTestId('fleet-plugin-assignment-form');
    const [audience, mode] = within(form).getAllByRole('combobox');
    await waitFor(() => expect(within(openSelect(audience)).getByRole('option', { name: 'Example Org / Edge' })).toBeInTheDocument());
    // All consumer projects already holds this offering, so only projects are offered.
    expect(screen.getAllByRole('option').map((o) => o.textContent)).toEqual(['Example Org / Edge', OTHER]);
    fireEvent.click(screen.getByRole('option', { name: 'Example Org / Edge' }));
    chooseOption(mode, 'Selected');
    fireEvent.click(await within(form).findByText('general-purpose-24c-128g'));
    fireEvent.click(screen.getByRole('button', { name: 'Grant access' }));

    expect(await written()).toEqual({
      method: 'POST',
      url: `${PROVIDER_API}/machineofferingassignments`,
      contentType: 'application/json',
      body: {
        apiVersion: 'provider.metal.datumapis.com/v1alpha1',
        kind: 'MachineOfferingAssignment',
        metadata: { name: `standard-metal.project.${PROJECT}` },
        spec: {
          machineOfferingRef: { name: 'standard-metal' },
          profiles: { mode: 'Selected', allowedProfiles: [{ name: 'general-purpose-24c-128g' }] },
          audience: { projectRef: { name: PROJECT } },
          state: 'Active',
        },
      },
    });
  });

  it('assigns an offering to every consumer project with all profiles', async () => {
    mockQuery(api.useOfferingAssignments, { data: [] });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-assignment-empty')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Grant access to Standard metal' }));
    const form = await screen.findByTestId('fleet-plugin-assignment-form');
    const [audience] = within(form).getAllByRole('combobox');
    await waitFor(() => expect(within(openSelect(audience)).getByRole('option', { name: 'All consumer projects' })).toBeInTheDocument());
    fireEvent.click(screen.getByRole('option', { name: 'All consumer projects' }));
    fireEvent.click(screen.getByRole('button', { name: 'Grant access' }));

    expect((await written()).body).toEqual({
      apiVersion: 'provider.metal.datumapis.com/v1alpha1',
      kind: 'MachineOfferingAssignment',
      metadata: { name: 'standard-metal.all-consumers' },
      spec: { machineOfferingRef: { name: 'standard-metal' }, audience: { entitledProjects: { enabled: true } }, state: 'Active' },
    });
  });

  it('requires a profile when the restriction is Selected', async () => {
    mockQuery(api.useOfferingAssignments, { data: [] });
    renderPage();
    fireEvent.click(screen.getByRole('button', { name: 'Grant access to Standard metal' }));
    const form = await screen.findByTestId('fleet-plugin-assignment-form');
    const [audience, mode] = within(form).getAllByRole('combobox');
    await waitFor(() => expect(within(openSelect(audience)).getByRole('option', { name: 'All consumer projects' })).toBeInTheDocument());
    fireEvent.click(screen.getByRole('option', { name: 'All consumer projects' }));
    chooseOption(mode, 'Selected');
    fireEvent.click(screen.getByRole('button', { name: 'Grant access' }));
    expect(await within(form).findByText('Choose at least one hardware profile.')).toBeInTheDocument();
    expect(writes()).toEqual([]);
  });

  it('changes an assignment to all profiles by removing its restriction', async () => {
    renderPage();
    const row = assignmentRow(await screen.findByText('Example Org / Edge').then((el) => el.textContent!));
    fireEvent.click(within(row).getByRole('button', { name: 'Change hardware profiles for Standard metal · Example Org / Edge' }));
    const form = await screen.findByTestId('fleet-plugin-assignment-profiles-form');
    expect(within(form).getAllByRole('combobox')).toHaveLength(1);
    chooseOption(within(form).getByRole('combobox'), 'All');
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    expect(await written()).toEqual({
      method: 'PATCH',
      url: `${PROVIDER_API}/machineofferingassignments/standard-metal.project.${PROJECT}`,
      contentType: 'application/merge-patch+json',
      body: { spec: { profiles: null } },
    });
  });

  it('suspends an active access grant with a merge patch of its state', async () => {
    renderPage('/plugins/metal-datumapis-com/offerings?tab=grants');
    fireEvent.click(screen.getByRole('button', { name: 'Suspend Standard metal · All consumer projects' }));
    const form = await screen.findByTestId('fleet-plugin-assignment-state-form');
    expect(within(form).getByTestId('fleet-plugin-assignment-state-effect')).toHaveTextContent('Bound Machines keep running; consumer projects can no longer create new ones from this offering.');
    fireEvent.click(screen.getByRole('button', { name: 'Suspend' }));
    expect(await written()).toEqual({
      method: 'PATCH',
      url: `${PROVIDER_API}/machineofferingassignments/standard-metal.all-consumers`,
      contentType: 'application/merge-patch+json',
      body: { spec: { state: 'Suspended' } },
    });
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent('Suspended Standard metal · All consumer projects.');
  });

  it('opens one offering from a link, with its assignments, and shows all again', async () => {
    mockQuery(api.useMachineOfferings, { data: [...OFFERINGS, { ...OFFERINGS[0], name: 'other-metal', label: 'Other metal', displayName: 'Other metal' }] });
    renderPage('/plugins/metal-datumapis-com/offerings?offering=standard-metal');
    const table = screen.getByTestId('fleet-plugin-offering-table');
    expect(within(table).getByText('Standard metal')).toBeInTheDocument();
    expect(within(table).queryByText('Other metal')).toBeNull();
    const note = screen.getByTestId('fleet-plugin-offering-filter');
    expect(note).toHaveTextContent('Showing Standard metal only.');
    fireEvent.click(within(note).getByRole('button', { name: 'Show all' }));
    await waitFor(() => expect(within(screen.getByTestId('fleet-plugin-offering-table')).getByText('Other metal')).toBeInTheDocument());
    expect(screen.queryByTestId('fleet-plugin-offering-filter')).toBeNull();
  });

  it('says when a linked offering does not exist', () => {
    renderPage('/plugins/metal-datumapis-com/offerings?offering=missing');
    expect(screen.getByTestId('fleet-plugin-offering-filter')).toHaveTextContent('No offering is named missing.');
  });

  it('resumes a suspended access grant', async () => {
    renderPage('/plugins/metal-datumapis-com/offerings?tab=grants');
    fireEvent.click(await screen.findByRole('button', { name: 'Resume Standard metal · Example Org / Edge' }));
    await screen.findByTestId('fleet-plugin-assignment-state-form');
    expect(screen.getByTestId('fleet-plugin-assignment-state-effect')).toHaveTextContent('The project can create Machines from this offering again.');
    fireEvent.click(screen.getByRole('button', { name: 'Resume' }));
    expect((await written()).body).toEqual({ spec: { state: 'Active' } });
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent('Resumed Standard metal · Example Org / Edge.');
  });

  it('shows a failed write inside the dialog', async () => {
    fetcher.mockImplementation(async () => Response.json({ error: 'machineofferingassignments is forbidden' }, { status: 403 }));
    renderPage('/plugins/metal-datumapis-com/offerings?tab=grants');
    fireEvent.click(screen.getByRole('button', { name: 'Suspend Standard metal · All consumer projects' }));
    const form = await screen.findByTestId('fleet-plugin-assignment-state-form');
    fireEvent.click(screen.getByRole('button', { name: 'Suspend' }));
    expect(await within(form).findByText('Permission denied (403)')).toBeInTheDocument();
    expect(within(form).queryByText(/is forbidden/)).toBeNull();
  });

  it('deletes an access grant once its name is typed', async () => {
    renderPage('/plugins/metal-datumapis-com/offerings?tab=grants');
    fireEvent.click(screen.getByRole('button', { name: 'Delete Standard metal · All consumer projects' }));
    const form = await screen.findByTestId('fleet-plugin-delete-form');
    fireEvent.change(form.querySelector('input[name="confirm"]') as HTMLInputElement, { target: { value: 'standard-metal.all-consumers' } });
    fireEvent.click(screen.getByRole('button', { name: 'Delete' }));
    expect(await written()).toMatchObject({ method: 'DELETE', url: `${PROVIDER_API}/machineofferingassignments/standard-metal.all-consumers` });
  });

  it('offers no control to change an assignment\'s offering or audience', async () => {
    renderPage();
    const row = assignmentRow('All consumer projects');
    expect(within(row).getAllByRole('button').filter((b) => !b.classList.contains('fleet-state-trigger')).map((b) => b.getAttribute('aria-label'))).toEqual([
      'Change hardware profiles for Standard metal · All consumer projects',
      'Suspend Standard metal · All consumer projects',
      'Delete Standard metal · All consumer projects',
    ]);
    fireEvent.click(within(row).getByRole('button', { name: /^Change hardware profiles/ }));
    const form = await screen.findByTestId('fleet-plugin-assignment-profiles-form');
    expect(form.querySelector('[name="audience"]')).toBeNull();
  });
});

describe('reserved-only offerings', () => {
  const RESERVED = toMachineOffering(FIXTURE_OFFERINGS.find((o) => o.metadata.name === 'central-metal-reserved')!);
  const reservedFor = (name: string, project: string) => CAPACITIES.map((c) => (c.name === name ? { ...c, reservedFor: project } : c));

  it('marks a reserved-only offering, lists who holds it through reservations, and counts reserved servers instead of free ones', async () => {
    mockQuery(api.useMachineOfferings, { data: [...OFFERINGS, RESERVED] });
    // central1-baremetal-04 and -09 are reserved for example-project-bravo in the fixture; reserve 01 for PROJECT too.
    mockQuery(api.useMachineCapacities, { data: reservedFor('central1-baremetal-01', PROJECT) });
    renderPage();
    await waitFor(() => expect(within(offeringRow('central-metal-reserved')).getByRole('link', { name: /^central-metal: / })).toHaveTextContent('central-metal · 3 reserved'));
    const row = offeringRow('central-metal-reserved');
    expect(within(offeringRow()).queryByTestId('fleet-plugin-offering-reserved-only')).toBeNull();
    const mark = within(row).getByTestId('fleet-plugin-offering-reserved-only');
    expect(mark).toHaveTextContent(/^Reservation$/);
    // Reservations depend on it: no Delete, while the ordinary offering keeps its own; Grant access and Edit stay, at least 36 px.
    expect(within(row).queryByRole('button', { name: /^Delete/ })).toBeNull();
    expect(within(offeringRow()).getByRole('button', { name: /^Delete/ })).toBeInTheDocument();
    for (const name of [/^Grant access/, /^Edit/]) expect(within(row).getByRole('button', { name }).parentElement).toHaveClass('fleet-offering-actions');
    expect(within(row).getByRole('link', { name: /^central-metal: / })).toHaveAccessibleName('central-metal: 3 of the servers in central-metal (fleet-provider) reserved for 2 projects');
    fireEvent.click(mark);
    const popover = await screen.findByTestId('fleet-plugin-offering-reserved-only-popover');
    expect(popover).toHaveTextContent('Sold only with a reservation: a project with a server in central-metal reserved for it creates Machines from central-metal-reserved. Reservations depend on it, so it cannot be deleted here.');
    const holders = within(popover).getByRole('list', { name: 'Held by' });
    await waitFor(() => expect(within(holders).getByRole('link', { name: 'Example Org / Edge' })).toHaveAttribute('href', `/plugins/metal-datumapis-com/machines?project=${PROJECT}`));
    expect(within(holders).getByRole('link', { name: 'example-project-bravo' })).toHaveAttribute('href', '/plugins/metal-datumapis-com/machines?project=example-project-bravo');
    expect(holders).toHaveTextContent('· 1 server');
    expect(holders).toHaveTextContent('· 2 servers');
  });

  it('says no server is reserved yet, and offers Delete while nothing is reserved through it', async () => {
    mockQuery(api.useMachineOfferings, { data: [RESERVED] });
    mockQuery(api.useMachineCapacities, { data: CAPACITIES.map((c) => ({ ...c, reservedFor: undefined, reservedForRef: undefined })) });
    renderPage();
    // Capacity is counted once the allocations answer; the popover opens on the settled row.
    await waitFor(() => expect(within(offeringRow('central-metal-reserved')).getByRole('link', { name: /^central-metal: / })).toHaveTextContent('central-metal · 0 reserved'));
    expect(within(offeringRow('central-metal-reserved')).getByRole('button', { name: /^Delete/ })).toBeInTheDocument();
    fireEvent.click(within(offeringRow('central-metal-reserved')).getByTestId('fleet-plugin-offering-reserved-only'));
    expect(await screen.findByTestId('fleet-plugin-offering-holders')).toHaveTextContent('No server is reserved yet.');
    const popover = screen.getByTestId('fleet-plugin-offering-reserved-only-popover');
    expect(popover).toHaveTextContent('Sold only with a reservation');
    expect(popover).not.toHaveTextContent('cannot be deleted');
  });

  it('offers no Delete on a reserved-only offering while its capacity is unread', async () => {
    mockQuery(api.useMachineOfferings, { data: [RESERVED] });
    mockQuery(api.useMachineCapacities, { data: undefined, error: new ApiError(403, 'forbidden') });
    renderPage();
    const row = await waitFor(() => offeringRow('central-metal-reserved'));
    expect(within(row).queryByRole('button', { name: /^Delete/ })).toBeNull();
  });

  it('creates a reserved-only offering from the checkbox, which explains itself', async () => {
    mockQuery(api.useMachineOfferings, { data: [] });
    renderPage();
    await waitFor(() => expect(fetcher.mock.calls.some(([url]) => String(url).includes('/machineallocations?'))).toBe(true));
    fireEvent.click(screen.getByRole('button', { name: /Create offering/ }));
    const form = await screen.findByTestId('fleet-plugin-offering-form');
    expect(within(form).getByTestId('fleet-plugin-offering-reserved-only-help')).toHaveAccessibleName(/^About reserved servers only: A project gets it, with no access grant, while a server in the pool is reserved for it/);
    fireEvent.change(form.querySelector('input[name="name"]') as HTMLInputElement, { target: { value: 'pool-reserved' } });
    fireEvent.click(within(form).getByText('compute-32c-256g'));
    chooseOption(within(form).getByRole('combobox'), 'central-metal · 2 free · 1 reserved of 14');
    fireEvent.click(within(form).getByText('Reserved servers only'));
    fireEvent.click(screen.getByRole('button', { name: 'Create' }));
    const write = await written();
    expect(write.body.spec.capacity).toEqual({ machineCapacities: { namespace: 'fleet-provider', selector: { matchLabels: { 'fleet.datumapis.com/capacity-pool': 'central-metal' } } }, reservedOnly: true });
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent('Created pool-reserved. Reserve a server in its pool for a project to sell it.');
  });

  it('turns reserved-only off in Edit by removing the field', async () => {
    mockQuery(api.useMachineOfferings, { data: [RESERVED] });
    renderPage();
    fireEvent.click(within(offeringRow('central-metal-reserved')).getByRole('button', { name: 'Edit central-metal-reserved' }));
    const form = await screen.findByTestId('fleet-plugin-offering-form');
    fireEvent.click(within(form).getByText('general-purpose-24c-128g'));
    fireEvent.click(within(form).getByText('general-purpose-24c-128g'));
    fireEvent.click(within(form).getByText('Reserved servers only'));
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    const write = await written();
    expect(write.method).toBe('PATCH');
    expect(write.body.spec.capacity).toEqual({ reservedOnly: null });
  });

  it('keeps Grant access, saying in a popover that it is not needed', async () => {
    mockQuery(api.useMachineOfferings, { data: [RESERVED] });
    renderPage();
    fireEvent.click(within(offeringRow('central-metal-reserved')).getByRole('button', { name: 'Grant access to central-metal-reserved' }));
    const form = await screen.findByTestId('fleet-plugin-assignment-form');
    expect(within(form).getByTestId('fleet-plugin-assignment-not-needed')).toHaveAccessibleName(/^Reserved only: not needed: A project with a server in central-metal reserved for it holds central-metal-reserved without an access grant\./);
  });
});
