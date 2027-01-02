import MachineList from './machine-list';
import * as api from '../lib/api';
import { ApiError } from '../lib/api';
import { FIXTURE_MACHINES, fixtureMachines } from '../lib/fixtures';
import { FIXTURE_CLASSES, FIXTURE_PROFILES } from '../lib/fixtures';
import { fixtureInstallList } from '../lib/install-fixtures';
import { BARE_METAL_DOCS_URL } from '../lib/docs';
import { toInstall } from '../installs';
import { FILTER_FNS, imageTip, machineRows, matchesSearch, statusOptions } from '../components/machine-table';
import { toCatalog, toMachineDetail as toMachine } from '../types';
import { INSTALL_WORDS, MACHINE_PAGE_WORDS as PAGE, MACHINE_WORDS, POWER_READING_WORDS, type MachineWordKey } from '../../../shared/wording';
import { fixtureMachine } from '../../../shared/wording-fixtures';
import { FLEET_SHARED_CSS } from '../../../shared/ui';
import { FLEET_CSS } from '../components/fleet-styles';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router';
import { toast } from '@datum-cloud/datum-ui/toast';
import { beforeEach, describe, expect, it, vi } from 'vitest';

vi.mock('../lib/api', async () => {
  const actual = await vi.importActual<typeof api>('../lib/api');
  return {
    ...actual,
    useMachines: vi.fn(),
    useCatalog: vi.fn(),
    useCreateMachine: vi.fn(),
    useReleaseMachine: vi.fn(),
    useProjectInstalls: vi.fn(),
  };
});

const useMachinesMock = vi.mocked(api.useMachines);
const releaseMock = vi.fn<(name: string) => Promise<void>>();
const createMock = vi.fn();

vi.mock('@datum-cloud/datum-ui/toast', () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

function mockResult(result: { data?: unknown; isLoading?: boolean; error?: unknown; refetch?: unknown }) {
  useMachinesMock.mockReturnValue({
    data: undefined,
    isLoading: false,
    error: null,
    refetch: vi.fn(),
    ...result,
  } as never);
}

function renderPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const page = render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={['/project/demo-project/services/fleet']}>
        <Routes>
          <Route path="/project/:projectId/services/:serviceSlug" element={<MachineList />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>
  );
  return { ...page, client };
}

beforeEach(() => {
  useMachinesMock.mockReset();
  releaseMock.mockReset();
  vi.mocked(api.useReleaseMachine).mockReturnValue({ mutateAsync: releaseMock } as never);
  vi.mocked(api.useCatalog).mockReturnValue({ data: toCatalog(FIXTURE_CLASSES, FIXTURE_PROFILES) } as never);
  vi.mocked(api.useCreateMachine).mockReturnValue({ mutate: createMock, isPending: false } as never);
  createMock.mockReset();
  vi.mocked(api.useProjectInstalls).mockReturnValue({ data: [], error: null } as never);
});

describe('MachineList', () => {
  it('queries machines for the routed project', () => {
    mockResult({ data: [] });
    renderPage();
    expect(useMachinesMock).toHaveBeenCalledWith('demo-project');
  });

  it('shows the loading state while fetching', () => {
    mockResult({ isLoading: true });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-loading')).toBeInTheDocument();
  });

  it('says who can give access on a 403, and links to the docs', () => {
    mockResult({ error: new ApiError(403, 'forbidden') });
    renderPage();
    const restricted = screen.getByTestId('fleet-plugin-restricted');
    expect(restricted).toHaveTextContent("You don't have permission to view this project's machines. Ask an organization owner for access.");
    expect(within(restricted).getByRole('link', { name: 'Read the bare metal docs' })).toHaveAttribute('href', BARE_METAL_DOCS_URL);
    expect(screen.queryByTestId('fleet-plugin-machine-empty')).toBeNull();
  });

  it('shows a retryable error on other failures, without the API text', () => {
    mockResult({ error: new ApiError(500, 'Request failed (500): /apis/metal.datumapis.com/v1alpha1/x') });
    renderPage();
    const error = screen.getByTestId('fleet-plugin-error');
    expect(error).toHaveTextContent("Couldn't load machines");
    expect(document.body.innerHTML).not.toContain('/apis/');
    expect(within(error).getByRole('button', { name: 'Retry' })).toBeInTheDocument();
  });

  it('shows the empty state with a starter card per profile when the project has no machines', () => {
    mockResult({ data: [] });
    renderPage();
    const empty = screen.getByTestId('fleet-plugin-machine-empty');
    expect(within(empty).getAllByTestId('fleet-plugin-profile-card')).toHaveLength(2);
    expect(empty).not.toHaveTextContent(/datumctl|Bound|coming soon|Use Compute|24 cores · 128Gi/);
    // The hero has its own Deploy button, so the header doesn't repeat it.
    expect(screen.getAllByRole('button', { name: /Deploy machine/ })).toHaveLength(1);
    expect(within(empty).getByRole('link', { name: 'Read the bare metal docs' })).toHaveAttribute('href', BARE_METAL_DOCS_URL);
  });

  // The second class exists but can't be deployed from yet.
  it.each([['no class', []], ['only a class that is not ready', FIXTURE_CLASSES.slice(1)]])(
    'says that Datum assigns servers, and offers no deploy, with %s',
    (_, classes) => {
      vi.mocked(api.useCatalog).mockReturnValue({ data: toCatalog(classes, FIXTURE_PROFILES) } as never);
      mockResult({ data: [] });
      renderPage();
      const empty = screen.getByTestId('fleet-plugin-machine-empty');
      expect(empty).toHaveTextContent('This project has no machines yet. Datum assigns servers to each project.');
      const docs = within(empty).getByRole('link', { name: 'Read the bare metal docs' });
      expect(docs).toHaveAttribute('href', BARE_METAL_DOCS_URL);
      expect(docs).toHaveAttribute('target', '_blank');
      expect(screen.queryByRole('button')).toBeNull();
      expect(screen.queryByTestId('fleet-plugin-offerings-failed')).toBeNull();
    }
  );

  it('waits for the catalog before it calls an empty project empty', () => {
    vi.mocked(api.useCatalog).mockReturnValue({ data: undefined, error: null } as never);
    mockResult({ data: [] });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-loading')).toBeInTheDocument();
    expect(screen.queryByTestId('fleet-plugin-machine-empty')).toBeNull();
  });

  it('says so when the catalog could not be read, and retries it', () => {
    const refetch = vi.fn();
    vi.mocked(api.useCatalog).mockReturnValue({ data: undefined, error: new ApiError(500, 'secret detail'), refetch } as never);
    mockResult({ data: [] });
    renderPage();
    const failed = screen.getByTestId('fleet-plugin-offerings-failed');
    expect(failed).toHaveTextContent("Couldn't check for hardware to deploy.");
    expect(document.body.innerHTML).not.toContain('secret detail');
    expect(screen.queryByRole('button', { name: /Deploy/ })).toBeNull();
    fireEvent.click(within(failed).getByRole('button', { name: 'Retry' }));
    expect(refetch).toHaveBeenCalledOnce();
  });

  // With real queries: a failed read that is tried again has no error until it ends.
  it.each([
    ['machines', 500, 'fleet-plugin-error'],
    ['machines', 403, 'fleet-plugin-restricted'],
    ['machineclasses', 500, 'fleet-plugin-offerings-failed'],
  ])('keeps the failure on the page while %s (%i) is read again', async (kind, status, shown) => {
    const actual = await vi.importActual<typeof api>('../lib/api');
    useMachinesMock.mockImplementation(actual.useMachines);
    vi.mocked(api.useCatalog).mockImplementation(actual.useCatalog);
    let answer: (() => void) | undefined;
    let reads = 0;
    const respond = (code: number) => new Response(JSON.stringify({ metadata: {}, items: [] }), { status: code });
    vi.stubGlobal('fetch', vi.fn((url: string) => {
      if (!new RegExp(`/${kind}\\b`).test(url)) return Promise.resolve(respond(200));
      reads += 1;
      if (reads === 1) return Promise.resolve(respond(status));
      return new Promise<Response>((resolve) => { answer = () => resolve(respond(200)); });
    }));
    try {
      const { client } = renderPage();
      await screen.findByTestId(shown);
      void client.refetchQueries();
      await waitFor(() => expect(answer).toBeDefined());
      await act(async () => { await new Promise((resolve) => setTimeout(resolve, 20)); });
      expect(screen.getByTestId(shown)).toBeInTheDocument();
      expect(screen.queryByTestId('fleet-plugin-loading')).toBeNull();
      await act(async () => answer?.());
      await waitFor(() => expect(screen.queryByTestId(shown)).toBeNull());
      expect(screen.getByTestId('fleet-plugin-machine-empty')).toBeInTheDocument();
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it('keeps the profiles when a refresh of the catalog fails', () => {
    vi.mocked(api.useCatalog).mockReturnValue({ data: toCatalog(FIXTURE_CLASSES, FIXTURE_PROFILES), error: new ApiError(500, 'x') } as never);
    mockResult({ data: [] });
    renderPage();
    expect(screen.getAllByTestId('fleet-plugin-profile-card')).toHaveLength(2);
  });

  it('offers nothing, and no Retry, to someone who may not read the catalog', () => {
    vi.mocked(api.useCatalog).mockReturnValue({ data: toCatalog(FIXTURE_CLASSES, FIXTURE_PROFILES), error: new ApiError(403, 'x') } as never);
    mockResult({ data: [] });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-machine-empty')).toHaveTextContent('Datum assigns servers');
    expect(screen.queryByRole('button')).toBeNull();
  });

  it('lists the fixture machines with their statuses', () => {
    mockResult({ data: FIXTURE_MACHINES.map(toMachine) });
    renderPage();

    const table = screen.getByTestId('fleet-plugin-machine-table');
    for (const [name, phase] of [
      ['example', 'Assigned'],
      ['build-runner', 'Waiting for capacity'],
      ['old-worker', 'Releasing'],
      ['web-1', 'Preparing'],
      ['train-03', 'Assigned'],
    ]) {
      const row = within(table).getByText(name).closest('tr');
      expect(row).not.toBeNull();
      expect(within(row as HTMLElement).getByText(phase)).toBeInTheDocument();
    }
    // Every fixture has a creation time, so no Created cell is blank.
    expect(within(table).getAllByText(/ ago$/)).toHaveLength(5);
  });

  // The shared wording test (ui/provider/src/wording.test.ts) holds staff
  // pages to the same table; this holds the customer's list to it. A machine
  // that holds its server reads as on its own page instead: here, with no OS
  // reported, Assigned.
  it('shows every shared machine word as the agreed customer word', () => {
    const keys = Object.keys(MACHINE_WORDS) as MachineWordKey[];
    mockResult({ data: keys.map((key) => toMachine(fixtureMachine(key))) });
    renderPage();
    const table = screen.getByTestId('fleet-plugin-machine-table');
    for (const key of keys) {
      const row = within(table).getByText(`m-${key}`).closest('tr') as HTMLElement;
      const word = key === 'ready' || key === 'allocated' ? PAGE.assigned.Unknown : MACHINE_WORDS[key].customer;
      expect(within(row).getByTestId('fleet-plugin-machine-status'), key).toHaveTextContent(new RegExp(`^${word}$`));
    }
  });

  // The page's chip, with the power left to the Power column.
  it.each([
    ['os-installed', PAGE.running],
    ['os-none', PAGE.readyForSystem],
    ['os-failed', PAGE.assigned.Unknown],
    ['os-allocation-only', PAGE.assigned.Unknown],
    ['os-releasing', 'Releasing'],
    ['rejected', 'Rejected'],
  ])('shows %s as its page does: %s', (name, word) => {
    vi.mocked(api.useProjectInstalls).mockReturnValue({ data: fixtureInstallList().map(toInstall), error: null } as never);
    const raw = fixtureMachines.list().find(({ metadata }) => metadata.name === name);
    mockResult({ data: [toMachine(raw as never)] });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-machine-status')).toHaveTextContent(new RegExp(`^${word}$`));
  });

  it('offers no first install while the installs are not known', () => {
    vi.mocked(api.useProjectInstalls).mockReturnValue({ data: undefined, error: new ApiError(500, 'x') } as never);
    const raw = fixtureMachines.list().find(({ metadata }) => metadata.name === 'os-none');
    mockResult({ data: [toMachine(raw as never)] });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-machine-status')).toHaveTextContent(new RegExp(`^${PAGE.assigned.Unknown}$`));
  });

  const headers = () => screen.getAllByRole('columnheader').map((h) => h.textContent);

  it('shows Address only when some machine has one, with the rest behind +N', () => {
    mockResult({ data: FIXTURE_MACHINES.map(toMachine) });
    const { unmount } = renderPage();
    expect(headers()).toEqual(['Name', 'Status', 'Operating system', 'Hardware profile', 'Location', 'Address', 'Power', 'Created', '']);
    const row = within(screen.getByTestId('fleet-plugin-machine-table')).getByText('web-1').closest('tr') as HTMLElement;
    expect(within(row).getByText('192.0.2.10')).toBeInTheDocument();
    expect(within(row).getByLabelText('and 2001:db8::10')).toHaveTextContent('+1');
    unmount();

    mockResult({ data: FIXTURE_MACHINES.slice(0, 3).map(toMachine) });
    renderPage();
    expect(headers()).not.toContain('Address');
  });

  it('pages a long list, so every machine can be reached', () => {
    const many = (count: number) => Array.from({ length: count }, (_, i) => toMachine({ ...FIXTURE_MACHINES[0], metadata: { name: `m-${String(i).padStart(3, '0')}` } }));
    mockResult({ data: many(120) });
    const { unmount } = renderPage();
    const table = screen.getByTestId('fleet-plugin-machine-table');
    expect(within(table).getAllByRole('link')).toHaveLength(50);
    expect(screen.getByText('Showing 1 to 50 of 120 rows')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Page 3' }));
    expect(within(table).getAllByRole('link')).toHaveLength(20);
    expect(within(table).getByText('m-119')).toBeInTheDocument();
    unmount();

    for (const [count, pager] of [[50, false], [51, true]] as const) {
      mockResult({ data: many(count) });
      const page = renderPage();
      expect(within(screen.getByTestId('fleet-plugin-machine-table')).getAllByRole('link')).toHaveLength(50);
      expect(!!screen.queryByRole('navigation', { name: 'Table pagination' })).toBe(pager);
      page.unmount();
    }
  });

  it('offers 50 or 100 machines a page', async () => {
    mockResult({ data: Array.from({ length: 120 }, (_, i) => toMachine({ ...FIXTURE_MACHINES[0], metadata: { name: `m-${i}` } })) });
    renderPage();
    const size = screen.getAllByRole('combobox').find((box) => box.textContent === '50') as HTMLElement;
    fireEvent.keyDown(size, { key: 'Enter' });
    expect((await screen.findAllByRole('option')).map((option) => option.textContent)).toEqual(['50', '100']);
    fireEvent.keyDown(screen.getByRole('option', { name: '100' }), { key: 'Enter' });
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-machine-table').querySelectorAll('tbody tr')).toHaveLength(100));
  });

  it('keeps the list when a refresh fails, and says so', () => {
    const refetch = vi.fn();
    mockResult({ data: FIXTURE_MACHINES.map(toMachine), error: new ApiError(500, 'secret detail'), refetch });
    renderPage();
    expect(screen.getByRole('link', { name: 'example' })).toBeInTheDocument();
    expect(screen.queryByTestId('fleet-plugin-error')).toBeNull();
    const note = screen.getByRole('status');
    expect(note).toHaveTextContent("Couldn't refresh machines. This may be out of date.");
    expect(document.body.innerHTML).not.toContain('secret detail');
    fireEvent.click(within(note).getByRole('button', { name: 'Retry' }));
    expect(refetch).toHaveBeenCalledOnce();
  });

  it('keeps the empty state when a refresh fails', () => {
    mockResult({ data: [], error: new ApiError(500, 'x') });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-machine-empty')).toBeInTheDocument();
    expect(screen.getByTestId('fleet-plugin-refresh-failed')).toBeInTheDocument();
  });

  it('hides the list once access is refused', () => {
    mockResult({ data: FIXTURE_MACHINES.map(toMachine), error: new ApiError(403, 'x') });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-restricted')).toBeInTheDocument();
    expect(screen.queryByTestId('fleet-plugin-machine-table')).toBeNull();
  });

  it('lists a machine whose status is partly written beside the others', () => {
    const partial = { ...FIXTURE_MACHINES[0], metadata: { name: 'half-written' }, status: { requestedHardware: {}, allocatedHardware: {}, power: {}, network: { interfaces: [{}] } } } as never;
    mockResult({ data: [FIXTURE_MACHINES[0], partial].map(toMachine) });
    renderPage();
    const row = screen.getByText('half-written').closest('tr') as HTMLElement;
    expect(within(row).getByText('Pending')).toBeInTheDocument();
    expect(screen.getByRole('link', { name: 'example' })).toBeInTheDocument();
  });

  it('always shows Location, even with one place', () => {
    mockResult({ data: FIXTURE_MACHINES.slice(0, 1).map(toMachine) });
    renderPage();
    expect(headers()).toContain('Location');
    const row = within(screen.getByTestId('fleet-plugin-machine-table')).getByText('example').closest('tr') as HTMLElement;
    expect(within(row).getByText('us-central-1')).toBeInTheDocument();
  });

  it('offers Status, Location and Class filters with the words the rows show', () => {
    const machines = FIXTURE_MACHINES.map(toMachine);
    const shown = [...machines.slice(0, 3), { ...machines[3], location: 'us-east-1', machineClass: 'gpu-metal' }];
    expect(statusOptions(machineRows(shown, [], true)).map((o) => o.label)).toEqual(['Waiting for capacity', 'Preparing', 'Assigned', 'Releasing']);
    mockResult({ data: shown });
    renderPage();
    const filters = screen.getByTestId('fleet-plugin-machine-filters');
    for (const label of ['Status: All', 'Location: All', 'Class: All']) {
      expect(within(filters).getByText(label)).toBeInTheDocument();
    }
  });

  it('narrows the rows to the chosen location', async () => {
    const machines = FIXTURE_MACHINES.map(toMachine);
    mockResult({ data: [...machines.slice(0, 3), { ...machines[3], location: 'us-east-1' }] });
    renderPage();
    const table = screen.getByTestId('fleet-plugin-machine-table');
    expect(within(table).getByText('example')).toBeInTheDocument();
    fireEvent.click(within(screen.getByTestId('fleet-plugin-machine-filters')).getByText('Location: All'));
    fireEvent.click(await screen.findByRole('option', { name: 'us-east-1' }));
    await waitFor(() => expect(within(table).queryByText('example')).not.toBeInTheDocument());
    expect(within(table).getByText('web-1')).toBeInTheDocument();
  });

  it('keeps the Status choices in one order, whatever the row order', () => {
    const rows = machineRows(fixtureMachines.list().map(toMachine), fixtureInstallList().map(toInstall), true);
    const labels = statusOptions(rows).map((o) => o.label);
    expect(statusOptions([...rows].reverse()).map((o) => o.label)).toEqual(labels);
    expect(labels).toContain(PAGE.running);
  });

  it('filters by the status the row shows', () => {
    expect(FILTER_FNS.status('Running', 'Running')).toBe(true);
    expect(FILTER_FNS.status('Assigned', 'Running')).toBe(false);
    expect(FILTER_FNS.status('Assigned', '')).toBe(true);
  });

  it('shows a setting not reached yet as Powering on, and the rest as readings', () => {
    mockResult({ data: FIXTURE_MACHINES.map(toMachine) });
    renderPage();
    const table = screen.getByTestId('fleet-plugin-machine-table');
    const power = (name: string) => within(within(table).getByText(name).closest('tr') as HTMLElement).queryByTestId('fleet-power');
    expect(power('web-1')).toHaveAttribute('data-state', 'pending');
    expect(power('web-1')).toHaveTextContent(POWER_READING_WORDS.pending.On);
    expect(power('example')).toHaveAttribute('data-state', 'Off');
    expect(power('example')).toHaveTextContent(/^Off$/);
    expect(power('build-runner')).toBeNull();
  });

  it('shows the OS status, muted when settled, with the last failed install beside it', () => {
    const os = (operatingSystem: object) => toMachine({ ...FIXTURE_MACHINES[0], status: { ...FIXTURE_MACHINES[0].status, operatingSystem } as never });
    const image = { name: 'debian-12', displayName: 'Debian 12', buildDate: '2026-12-15' };
    mockResult({
      data: [
        { ...os({ state: 'Installed', current: { installationRef: { name: 'a' }, image } }), name: 'settled' },
        { ...os({ state: 'Installing', attempt: { installationRef: { name: 'b' }, image } }), name: 'working' },
        { ...os({ state: 'Unknown', lastFailure: { installationRef: { name: 'c' }, image, outcome: 'Failed' } }), name: 'failed' },
      ],
    });
    renderPage();
    const table = screen.getByTestId('fleet-plugin-machine-table');
    const row = (name: string) => within(table).getByText(name).closest('tr') as HTMLElement;
    expect(within(row('settled')).getByTestId('fleet-os-status')).toHaveAttribute('data-tone', 'settled');
    expect(within(row('settled')).getByTestId('fleet-os-status')).toHaveTextContent(/^Debian 12$/);
    expect(within(row('working')).getByTestId('fleet-os-status')).toHaveTextContent('Debian 12 · Installing');
    expect(within(row('failed')).getByTestId('fleet-os-status')).toHaveAttribute('data-tone', 'attention');
    expect(within(row('failed')).getByTestId('fleet-last-install')).toHaveClass('fleet-bad');
    expect(within(row('settled')).queryByTestId('fleet-last-install')).toBeNull();
    expect(matchesSearch(machineRows([os({ state: 'Installing', attempt: { installationRef: { name: 'b' }, image } })], [], true)[0], 'installing')).toBe(true);
  });

  it('cuts a long settled image name short at the column width, and keeps the badge of one at work whole', () => {
    const os = (operatingSystem: object) => toMachine({ ...FIXTURE_MACHINES[0], status: { ...FIXTURE_MACHINES[0].status, operatingSystem } as never });
    const image = { name: 'image-with-a-name-far-longer-than-the-column' };
    mockResult({
      data: [
        { ...os({ state: 'Installed', current: { installationRef: { name: 'a' }, image } }), name: 'settled' },
        { ...os({ state: 'Installing', attempt: { installationRef: { name: 'b' }, image } }), name: 'working' },
      ],
    });
    renderPage();
    const table = screen.getByTestId('fleet-plugin-machine-table');
    const cell = (name: string) => within(within(table).getByText(name).closest('tr') as HTMLElement).getByTestId('fleet-plugin-os-cell');
    // The ellipsis needs it on the element holding the text, inside the tooltip trigger.
    const settled = within(cell('settled')).getByTestId('fleet-os-status');
    expect(settled).toHaveClass('truncate', 'block');
    expect(settled).toHaveTextContent(image.name);
    expect(settled.parentElement).toHaveAttribute('tabindex', '0');
    // The tooltip's own wrapper sits between, so the cut covers every box below it.
    expect(settled.closest('.fleet-os-cut')).not.toBeNull();
    // The host ships no max-w-44 utility, so the cap is the plugin's own.
    expect(cell('settled')).toHaveClass('fleet-os-cell');
    expect(FLEET_CSS).toContain('.fleet-os-cell { min-width: 0; max-width: 11rem; }');
    expect(FLEET_SHARED_CSS).toContain('.fleet-os-cut :not([role="tooltip"], [role="tooltip"] *) { min-width: 0; max-width: 100%; }');
    expect(within(cell('working')).getByTestId('fleet-os-status')).not.toHaveClass('truncate');
  });

  it.each([
    [{ label: 'raw-name', name: 'raw-name' }, { title: 'raw-name' }],
    [{ label: 'Debian 12', name: 'debian-12', build: 'Debian 12 (15 Dec build)' }, { title: 'Debian 12 (15 Dec build)', name: 'debian-12' }],
    [{ label: 'Debian 12', name: 'debian-12' }, { title: 'Debian 12', name: 'debian-12' }],
  ])('names an installed image in its tooltip without repeating itself: %o', (image, tip) => {
    expect(imageTip(image)).toEqual(tip);
  });

  it('searches the status labels shown, not the phases behind them', () => {
    const machines = machineRows(FIXTURE_MACHINES.map(toMachine), [], true);
    const found = (q: string) => machines.filter((m) => matchesSearch(m, q)).map((m) => m.name);
    expect(found('waiting')).toEqual(['build-runner']);
    expect(found('Preparing')).toEqual(['web-1']);
    expect(found('bound')).toEqual([]);
    expect(found('192.0.2')).toEqual(['web-1']);
  });

  it('uses the same Release icon as the detail page', () => {
    mockResult({ data: FIXTURE_MACHINES.map(toMachine) });
    renderPage();
    expect(screen.getByRole('button', { name: 'Release example' }).querySelector('svg')).toHaveClass('lucide-trash-2');
  });

  const headerDeploy = () => screen.queryByRole('button', { name: 'Deploy machine' });
  const catalog = toCatalog(FIXTURE_CLASSES, FIXTURE_PROFILES);

  it.each([
    ['something to deploy', { data: catalog }, true],
    ['something to deploy and a failed refresh', { data: catalog, error: new ApiError(500, 'x') }, true],
    ['nothing to deploy', { data: [] }, false],
    ['a catalog still loading', { data: undefined, error: null }, false],
    ['a catalog that could not be read', { data: undefined, error: new ApiError(500, 'x') }, false],
    ['a catalog the person may not read', { data: catalog, error: new ApiError(403, 'x') }, false],
  ])('beside machines, with %s, shows the header Deploy button only if it can deploy', (_, read, shown) => {
    vi.mocked(api.useCatalog).mockReturnValue(read as never);
    mockResult({ data: FIXTURE_MACHINES.map(toMachine) });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-machine-table')).toBeInTheDocument();
    if (shown) expect(headerDeploy()).toBeEnabled();
    else expect(headerDeploy()).toBeNull();
  });

  // With a real query: each try of a failed read starts without data or an error.
  it('keeps the header Deploy button hidden while a failed catalog is read again, then shows it', async () => {
    const actual = await vi.importActual<typeof api>('../lib/api');
    vi.mocked(api.useCatalog).mockImplementation(actual.useCatalog);
    mockResult({ data: FIXTURE_MACHINES.map(toMachine) });
    const list = (items: unknown[], status = 200) => new Response(JSON.stringify({ metadata: {}, items }), { status });
    let answer: (() => void) | undefined;
    let reads = 0;
    vi.stubGlobal('fetch', vi.fn((url: string) => {
      if (!url.includes('/machineclasses')) return Promise.resolve(list(FIXTURE_PROFILES));
      reads += 1;
      if (reads === 1) return Promise.resolve(list([], 500));
      return new Promise<Response>((resolve) => { answer = () => resolve(list(FIXTURE_CLASSES)); });
    }));
    try {
      const { client } = renderPage();
      expect(headerDeploy()).toBeNull();
      await waitFor(() => expect(client.isFetching()).toBe(0));
      expect(headerDeploy()).toBeNull();
      void client.refetchQueries();
      await waitFor(() => expect(answer).toBeDefined());
      expect(headerDeploy()).toBeNull();
      await act(async () => answer?.());
      await waitFor(() => expect(headerDeploy()).toBeEnabled());
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it('says why a class can not be deployed from yet', () => {
    const [cls] = FIXTURE_CLASSES;
    const pending = { ...cls, spec: { source: { publisherRef: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: 'datum-cloud' }, machineOfferingRef: { name: 'central-metal' } } }, status: {} };
    vi.mocked(api.useCatalog).mockReturnValue({ data: toCatalog([pending], FIXTURE_PROFILES) } as never);
    mockResult({ data: FIXTURE_MACHINES.map(toMachine) });
    renderPage();
    const card = screen.getByTestId('fleet-plugin-offering-unavailable');
    expect(card).toHaveTextContent('Setting up');
    expect(card).toHaveAttribute('aria-disabled', 'true');
    expect(card).toHaveAccessibleName("standard-metal isn't ready to deploy from yet.");
    expect(screen.queryByRole('button', { name: 'Deploy machine' })).toBeNull();
  });

  it('never shows a class condition message or the provider project', () => {
    const failed = {
      metadata: { name: 'broken-metal' },
      spec: { source: { publisherRef: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: 'provider-project' }, machineOfferingRef: { name: 'broken-metal' } } },
      status: { conditions: [{ type: 'SourceResolved', status: 'False' as const, reason: 'NotFound', message: 'Not published to tenant-b.' }] },
    };
    vi.mocked(api.useCatalog).mockReturnValue({ data: toCatalog([...FIXTURE_CLASSES, failed], FIXTURE_PROFILES) } as never);
    mockResult({ data: FIXTURE_MACHINES.map(toMachine) });
    renderPage();
    const available = screen.getByTestId('fleet-plugin-available');
    expect(within(available).getAllByTestId('fleet-plugin-offering-unavailable')).toHaveLength(2);
    expect(available).not.toHaveTextContent(/Profiles from|resolve/);
    expect(document.body.innerHTML).not.toMatch(/tenant-b|provider-project|datum-cloud|from datum/);
  });

  it('offers each class only in the Locations it has servers in', () => {
    const [cls] = FIXTURE_CLASSES;
    const twoPlaces = { ...cls, status: { ...cls.status, resolvedClass: { ...cls.status!.resolvedClass, locations: [{ name: 'ex-west-1' }, { name: 'us-central-1' }] } } };
    vi.mocked(api.useCatalog).mockReturnValue({ data: toCatalog([twoPlaces], FIXTURE_PROFILES) } as never);
    mockResult({ data: FIXTURE_MACHINES.map(toMachine) });
    renderPage();
    for (const location of ['ex-west-1', 'us-central-1']) {
      expect(screen.getByRole('button', { name: `Deploy general-purpose-24c-128g from standard-metal in ${location}` })).toBeInTheDocument();
    }
  });

  it('shows a class with no servers as one disabled card, and offers nothing to deploy', () => {
    const [cls] = FIXTURE_CLASSES;
    const nowhere = { ...cls, status: { ...cls.status, resolvedClass: { ...cls.status!.resolvedClass, locations: [] } } };
    vi.mocked(api.useCatalog).mockReturnValue({ data: toCatalog([nowhere], FIXTURE_PROFILES) } as never);
    mockResult({ data: FIXTURE_MACHINES.map(toMachine) });
    renderPage();
    const card = screen.getByTestId('fleet-plugin-offering-unavailable');
    expect(card).toHaveTextContent('No servers');
    expect(card).toHaveAccessibleName('standard-metal has no servers you can deploy yet.');
    expect(screen.queryByTestId('fleet-plugin-profile-card')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Deploy machine' })).toBeNull();
  });

  it('lists the profiles available to deploy under the table', () => {
    mockResult({ data: FIXTURE_MACHINES.map(toMachine) });
    renderPage();
    const available = screen.getByTestId('fleet-plugin-available');
    expect(within(available).getByText('general-purpose-24c-128g')).toBeInTheDocument();
  });

  it('suggests a machine name that deploys unchanged, and a new one on reopening', async () => {
    mockResult({ data: FIXTURE_MACHINES.map(toMachine) });
    renderPage();
    const open = async () => {
      fireEvent.click(
        screen.getByRole('button', { name: 'Deploy general-purpose-24c-128g from standard-metal in us-central-1' })
      );
      const form = await screen.findByTestId('fleet-plugin-deploy-form');
      expect(form).toHaveTextContent("Also the server's hostname.");
      return (within(form).getByRole('textbox') as HTMLInputElement).value;
    };
    const first = await open();
    expect(first).toMatch(/^machine-[0-9a-hjkmnp-tv-z]{5}$/);
    fireEvent.keyDown(screen.getByTestId('fleet-plugin-deploy-form'), { key: 'Escape' });
    await waitFor(() => expect(screen.queryByTestId('fleet-plugin-deploy-form')).toBeNull());
    const second = await open();
    expect(second).not.toBe(first);

    fireEvent.click(screen.getByRole('button', { name: 'Deploy' }));
    await waitFor(() =>
      expect(createMock).toHaveBeenCalledWith(expect.objectContaining({ name: second }), expect.anything())
    );
  });

  it('deploys from a profile card with that profile chosen', async () => {
    mockResult({ data: FIXTURE_MACHINES.map(toMachine) });
    renderPage();
    fireEvent.click(
      screen.getByRole('button', { name: 'Deploy general-purpose-24c-128g from standard-metal in us-central-1' })
    );

    const form = await screen.findByTestId('fleet-plugin-deploy-form');
    const summary = within(form).getByTestId('fleet-plugin-deploy-summary');
    expect(summary).toHaveTextContent('24 cores128Giamd64');
    expect(summary).not.toHaveTextContent(/standard-metal|us-central-1|None/);
    fireEvent.change(within(form).getByRole('textbox'), { target: { value: 'new-runner' } });
    fireEvent.click(screen.getByRole('button', { name: 'Deploy' }));

    await waitFor(() =>
      expect(createMock).toHaveBeenCalledWith(
        { name: 'new-runner', machineClass: 'standard-metal', machineProfile: 'general-purpose-24c-128g', location: 'us-central-1' },
        expect.anything()
      )
    );
  });

  it('reports a failed deploy in its own words, never the API text', async () => {
    mockResult({ data: FIXTURE_MACHINES.map(toMachine) });
    renderPage();
    for (const [error, said] of [
      [new ApiError(403, 'machines.metal.datumapis.com is forbidden: User "u" cannot create'), "You don't have permission to deploy machines in this project."],
      [new ApiError(409, 'machines.metal.datumapis.com "new-runner" already exists'), 'A machine named new-runner already exists.'],
      [new ApiError(500, 'Request failed (500)'), "Couldn't deploy the machine."],
    ] as const) {
      createMock.mockImplementationOnce((_input, { onError }) => onError(error));
      vi.mocked(toast.error).mockClear();
      fireEvent.click(screen.getByRole('button', { name: 'Deploy general-purpose-24c-128g from standard-metal in us-central-1' }));
      const form = await screen.findByTestId('fleet-plugin-deploy-form');
      fireEvent.change(within(form).getByRole('textbox'), { target: { value: 'new-runner' } });
      fireEvent.click(screen.getByRole('button', { name: 'Deploy' }));
      await waitFor(() => expect(toast.error).toHaveBeenCalledWith(said));
      fireEvent.keyDown(document.activeElement ?? document.body, { key: 'Escape' });
      await waitFor(() => expect(screen.queryByTestId('fleet-plugin-deploy-form')).toBeNull());
    }
  });

  it('links each machine to its detail page', () => {
    mockResult({ data: FIXTURE_MACHINES.map(toMachine) });
    renderPage();
    expect(screen.getByRole('link', { name: 'build-runner' })).toHaveAttribute(
      'href',
      '/project/demo-project/services/fleet/build-runner'
    );
  });

  it('releases a machine from its row once the name is typed', async () => {
    releaseMock.mockResolvedValue();
    mockResult({ data: FIXTURE_MACHINES.map(toMachine) });
    renderPage();
    fireEvent.click(screen.getByRole('button', { name: 'Release example' }));

    const dialog = await screen.findByRole('dialog');
    expect(dialog).toHaveTextContent("You lose the server and the data on it. This can't be undone.");
    expect(dialog).not.toHaveTextContent(/pool/);
    expect(within(dialog).getByRole('textbox')).toHaveAttribute('placeholder', 'example');
    const confirm = within(dialog).getByRole('button', { name: 'Release' });
    expect(confirm).toBeDisabled();
    fireEvent.change(within(dialog).getByRole('textbox'), { target: { value: 'example' } });
    fireEvent.click(confirm);

    expect(api.useReleaseMachine).toHaveBeenCalledWith('demo-project');
    await waitFor(() => expect(releaseMock).toHaveBeenCalledWith('example'));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  });

  it.each([
    ['read', { data: fixtureInstallList().map(toInstall), error: null }, true],
    ['refused', { data: fixtureInstallList().map(toInstall), error: new ApiError(403, 'x') }, false],
  ])('warns on Release that an install is running when the installs are %s: %s', async (_, read, warns) => {
    vi.mocked(api.useProjectInstalls).mockReturnValue(read as never);
    const raw = fixtureMachines.list().find(({ metadata }) => metadata.name === 'os-starting');
    mockResult({ data: [toMachine(raw as never)] });
    renderPage();
    fireEvent.click(screen.getByRole('button', { name: 'Release os-starting' }));
    const dialog = await screen.findByRole('dialog');
    if (warns) expect(dialog).toHaveTextContent(INSTALL_WORDS.releaseNote);
    else expect(dialog).not.toHaveTextContent(INSTALL_WORDS.releaseNote);
  });

  it('offers no release for a machine that is already releasing', () => {
    mockResult({ data: FIXTURE_MACHINES.map(toMachine) });
    renderPage();
    expect(screen.getByRole('button', { name: 'Release build-runner' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Release old-worker' })).toBeNull();
  });
});
