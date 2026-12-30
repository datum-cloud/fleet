import MachineDetail from './machine-detail';
import * as api from '../lib/api';
import { ApiError } from '../lib/api';
import { FIXTURE_CLASSES, FIXTURE_MACHINES, FIXTURE_PROFILES } from '../lib/fixtures';
import { toCatalog, toMachineDetail, type RawMachine } from '../types';
import { MACHINE_PAGE_WORDS as PAGE, MACHINE_WORDS, POWER_READING_WORDS, REASON_WORDS, type MachineWordKey } from '../../../shared/wording';
import { fixtureMachine } from '../../../shared/wording-fixtures';
import { toast } from '@datum-cloud/datum-ui/toast';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router';
import { beforeEach, describe, expect, it, vi } from 'vitest';

// With installs on, whatever the page ships with.
vi.mock('../install-switch', () => ({ INSTALLS_OFFERED: true }));

vi.mock('../lib/api', async () => {
  const actual = await vi.importActual<typeof api>('../lib/api');
  return { ...actual, useMachine: vi.fn(), useReleaseMachine: vi.fn(), useCatalog: vi.fn(), useSetMachinePower: vi.fn(), useRestartMachine: vi.fn(), useInstalls: vi.fn(), useImages: vi.fn() };
});

const powerMock = vi.fn<(input: { name: string; state: 'On' | 'Off' }) => Promise<void>>();
const useSetPowerMock = vi.mocked(api.useSetMachinePower);
const restartMock = vi.fn<(name: string) => Promise<void>>();
const useRestartMock = vi.mocked(api.useRestartMachine);
const useCatalogMock = vi.mocked(api.useCatalog);
const CATALOG = toCatalog(FIXTURE_CLASSES, FIXTURE_PROFILES);

const useMachineMock = vi.mocked(api.useMachine);
const releaseMock = vi.fn<(name: string) => Promise<void>>();
const useReleaseMock = vi.mocked(api.useReleaseMachine);

vi.mock('@datum-cloud/datum-ui/toast', () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

function mockResult(result: { data?: unknown; isLoading?: boolean; error?: unknown }) {
  useMachineMock.mockReturnValue({
    data: undefined,
    isLoading: false,
    error: null,
    refetch: vi.fn(),
    ...result,
  } as never);
}

function renderPage(name = 'example') {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[`/project/p1/services/metal-datumapis-com/${name}`]}>
        <Routes>
          <Route path="/project/:projectId/services/:serviceSlug/:machineName" element={<MachineDetail />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>
  );
}

beforeEach(() => {
  useMachineMock.mockReset();
  releaseMock.mockReset();
  useReleaseMock.mockReturnValue({ mutateAsync: releaseMock } as never);
  powerMock.mockReset();
  useSetPowerMock.mockReturnValue({ mutateAsync: powerMock } as never);
  restartMock.mockReset();
  useRestartMock.mockReturnValue({ mutateAsync: restartMock } as never);
  useCatalogMock.mockReturnValue({ data: CATALOG } as never);
  vi.mocked(api.useInstalls).mockReturnValue({ data: [], error: null } as never);
  vi.mocked(api.useImages).mockReturnValue({ data: [], error: null } as never);
});

type Menu = 'power' | 'more';
/** Opens one of the header's menus and returns the names of its items. */
function openMenu(menu: Menu) {
  fireEvent.keyDown(screen.getByTestId(`fleet-plugin-${menu}-menu`), { key: 'Enter' });
  return screen.getAllByRole('menuitem').map((item) => item.textContent);
}
function choose(menu: Menu, name: string) {
  openMenu(menu);
  fireEvent.click(screen.getByRole('menuitem', { name }));
}

async function typeAndConfirm(button: string, name: string) {
  choose('power', button);
  const dialog = await screen.findByRole('dialog');
  const confirm = within(dialog).getByRole('button', { name: button });
  expect(confirm).toBeDisabled();
  fireEvent.change(within(dialog).getByRole('textbox'), { target: { value: name.slice(0, -1) } });
  expect(confirm).toBeDisabled();
  fireEvent.change(within(dialog).getByRole('textbox'), { target: { value: name } });
  expect(confirm).toBeEnabled();
  fireEvent.click(confirm);
  await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
}

describe('MachineDetail power', () => {
  const example = FIXTURE_MACHINES[0];
  const ago = (minutes: number) => new Date(Date.now() - minutes * 60_000).toISOString();
  const withPower = (
    intent: 'On' | 'Off' | undefined,
    observed: 'On' | 'Off' | 'Unknown',
    { readAgo = 1, pendingFor, request }: { readAgo?: number; pendingFor?: number; request?: { reason: string; message: string } } = {}
  ): RawMachine => ({
    ...example,
    spec: { ...example.spec, ...(intent && { powerState: intent }) },
    status: {
      ...example.status,
      power: { state: observed, observedAt: ago(readAgo), ...(pendingFor !== undefined && { pendingSince: ago(pendingFor) }) },
      conditions: [...(example.status?.conditions ?? []), ...(request ? [{ type: 'PowerRequestFulfilled', status: 'False' as const, ...request }] : [])],
    },
  });
  const reading = () => within(screen.getByTestId('fleet-plugin-machine-details')).getByTestId('fleet-power');

  it('powers a machine on, then off, each after its name is typed', async () => {
    powerMock.mockResolvedValue();
    mockResult({ data: toMachineDetail(withPower(undefined, 'Off')) });
    const { unmount } = renderPage();
    await typeAndConfirm('Power on', 'example');
    expect(useSetPowerMock).toHaveBeenCalledWith('p1');
    expect(powerMock).toHaveBeenLastCalledWith({ name: 'example', state: 'On' });
    expect(toast.success).toHaveBeenCalledWith('Requested power on for example');
    unmount();

    // Fleet reports the server on: the page now offers Off.
    mockResult({ data: toMachineDetail(withPower('On', 'On')) });
    renderPage();
    expect(openMenu('power')).toEqual(['Power off', 'Restart']);
    fireEvent.keyDown(screen.getByRole('menu'), { key: 'Escape' });
    await typeAndConfirm('Power off', 'example');
    expect(powerMock).toHaveBeenLastCalledWith({ name: 'example', state: 'Off' });
  });

  it('offers Off while a requested power on is still on its way, and says Powering on', () => {
    mockResult({ data: toMachineDetail(withPower('On', 'Off', { pendingFor: 1 })) });
    renderPage();
    expect(openMenu('power')).toEqual(['Power off']);
    expect(reading()).toHaveAttribute('data-state', 'pending');
    expect(reading()).toHaveTextContent(POWER_READING_WORDS.pending.On);
    expect(reading()).not.toHaveClass('fleet-warn');
    const note = screen.getByTestId('fleet-plugin-power-request');
    expect(note).toHaveAttribute('data-state', 'pending');
    expect(note).not.toHaveAttribute('data-slow');
  });

  // Only Fleet's pendingSince says a setting waits: another job may hold the server.
  it('shows a setting that differs from the reading as the reading until Fleet says it waits', () => {
    mockResult({ data: toMachineDetail(withPower('On', 'Off')) });
    renderPage();
    expect(reading()).toHaveAttribute('data-state', 'Off');
    expect(screen.queryByTestId('fleet-plugin-power-request')).toBeNull();
  });

  it("says the API's sentence, in amber, once a setting is slow", async () => {
    const message = 'The server did not turn on in time. Datum tries again.';
    mockResult({ data: toMachineDetail(withPower('On', 'Off', { pendingFor: 14, request: { reason: 'Retrying', message } })) });
    renderPage();
    expect(reading()).toHaveAttribute('data-slow', 'true');
    expect(reading()).toHaveClass('fleet-warn');
    const note = screen.getByTestId('fleet-plugin-power-request');
    expect(note).toHaveAttribute('data-slow', 'true');
    expect(note).toHaveTextContent(message);
    choose('power', 'Power off');
    expect(await screen.findByRole('dialog')).toHaveTextContent(message);
  });

  it("says the API's sentence for a request that ended without effect", () => {
    const message = 'The restart ended and the server did not restart.';
    mockResult({ data: toMachineDetail(withPower('On', 'On', { request: { reason: 'Failed', message } })) });
    renderPage();
    const note = screen.getByTestId('fleet-plugin-power-request');
    expect(note).toHaveAttribute('data-state', 'held');
    expect(note).toHaveTextContent(message);
  });

  it('reads a stale or Unknown reading as unknown, never as a state to power to', () => {
    for (const [observed, options] of [
      ['On', { readAgo: 3 * 60 }],
      ['Unknown', {}],
    ] as const) {
      mockResult({ data: toMachineDetail(withPower(undefined, observed, options)) });
      const { unmount } = renderPage();
      expect(openMenu('power')).toEqual(['Power on']);
      fireEvent.keyDown(screen.getByRole('menu'), { key: 'Escape' });
      if (observed === 'On') {
        // A stale reading keeps its value, muted with a clock mark.
        expect(reading()).toHaveAttribute('data-stale', 'true');
        expect(reading()).toHaveTextContent('On');
      } else {
        expect(reading()).toHaveTextContent('Unknown');
      }
      unmount();
    }
  });

  it('keeps the dialog open and explains a forbidden power change', async () => {
    powerMock.mockRejectedValue(new ApiError(403, 'machines "example" is forbidden'));
    mockResult({ data: toMachineDetail(withPower(undefined, 'Off')) });
    renderPage();
    choose('power', 'Power on');
    const dialog = await screen.findByRole('dialog');
    fireEvent.change(within(dialog).getByRole('textbox'), { target: { value: 'example' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Power on' }));
    await waitFor(() =>
      expect(toast.error).toHaveBeenCalledWith("You don't have permission to change this machine's power.")
    );
    expect(screen.getByRole('dialog')).toBeInTheDocument();
  });

  it('offers no power without a server, without power control in the class, or while releasing', () => {
    for (const [raw, name, catalog] of [
      [FIXTURE_MACHINES[1], 'build-runner', CATALOG],
      [FIXTURE_MACHINES[2], 'old-worker', CATALOG],
      [example, 'example', CATALOG.map((o) => ({ ...o, powerControl: false }))],
      [example, 'example', undefined],
    ] as const) {
      useCatalogMock.mockReturnValue({ data: catalog } as never);
      mockResult({ data: toMachineDetail(raw) });
      const { unmount } = renderPage(name);
      expect(screen.getByTestId('fleet-plugin-machine-server')).toBeInTheDocument();
      expect(screen.queryByTestId('fleet-plugin-power-menu')).toBeNull();
      unmount();
    }
  });

  it('restarts a machine that is on, once, after its name is typed', async () => {
    restartMock.mockResolvedValue();
    mockResult({ data: toMachineDetail(withPower('On', 'On')) });
    renderPage();
    await typeAndConfirm('Restart', 'example');
    expect(useRestartMock).toHaveBeenCalledWith('p1');
    expect(restartMock).toHaveBeenCalledTimes(1);
    expect(restartMock).toHaveBeenLastCalledWith('example');
    expect(toast.success).toHaveBeenCalledWith('Requested a restart of example');
  });

  it('offers no restart for a machine that is off or whose power is unknown', () => {
    for (const observed of ['Off', 'Unknown'] as const) {
      mockResult({ data: toMachineDetail(withPower(undefined, observed)) });
      const { unmount } = renderPage();
      expect(openMenu('power')).not.toContain('Restart');
      unmount();
    }
  });

  it('refuses a restart while power is set to Off, and says to power on first', () => {
    for (const observed of ['Off', 'On'] as const) {
      mockResult({ data: toMachineDetail(withPower('Off', observed)) });
      const { unmount } = renderPage();
      openMenu('power');
      expect(screen.getByTestId('fleet-plugin-restart-button')).toHaveAttribute('aria-disabled', 'true');
      expect(screen.getByRole('menu')).toHaveAccessibleDescription(PAGE.menus.restartRefused);
      fireEvent.click(screen.getByTestId('fleet-plugin-restart-button'));
      expect(screen.queryByRole('dialog')).toBeNull();
      unmount();
    }
  });

  it('offers no Console until its API exists', () => {
    mockResult({ data: toMachineDetail(example) });
    renderPage();
    expect(screen.queryByText(/Console/)).toBeNull();
  });
});

describe('MachineDetail without a server', () => {
  const hold = () => screen.getByTestId('fleet-plugin-machine-hold');
  const withBound = (reason: string): RawMachine => {
    const raw = fixtureMachine('waiting');
    const conditions = [{ type: 'Accepted', status: 'True' as const }, { type: 'Bound', status: 'False' as const, reason, message: 'secret text' }];
    // As a server that was taken back still reads.
    return { ...raw, status: { ...raw.status, conditions, requestedHardware: FIXTURE_MACHINES[0].status?.requestedHardware, allocatedHardware: { hardware: { cpu: { cores: 7 } } } } };
  };

  it.each(['pending', 'waiting', 'awaiting-delivery'] as const)('says a server is on its way while %s', (key) => {
    mockResult({ data: toMachineDetail(fixtureMachine(key)) });
    renderPage(`m-${key}`);
    expect(hold()).toHaveTextContent(PAGE.server.onItsWay);
    expect(screen.queryByTestId('fleet-plugin-machine-failed-hint')).toBeNull();
  });

  it('says why a request was refused and what to do, never the message', () => {
    mockResult({ data: toMachineDetail(fixtureMachine('rejected')) });
    renderPage('m-rejected');
    expect(hold()).toHaveTextContent(REASON_WORDS.QuotaDenied.customer ?? 'missing');
    expect(screen.getByTestId('fleet-plugin-machine-failed-hint')).toHaveTextContent('Release this machine, or contact support with its name, m-rejected.');
    expect(document.body).not.toHaveTextContent(PAGE.server.onItsWay);
  });

  it.each([['ReclaimedByProvider', 'Taken back'], ['RecoveredByStaff', 'Taken back'], ['CustodyLost', 'No server assigned']])('never says one is coming after %s', (reason, chip) => {
    mockResult({ data: toMachineDetail(withBound(reason)) });
    renderPage('m-waiting');
    expect(screen.getByTestId('fleet-plugin-machine-status')).toHaveTextContent(chip);
    if (reason === 'CustodyLost') expect(hold()).toHaveTextContent(PAGE.hold.custodyLost);
    expect(hold()).toHaveTextContent(PAGE.server.none);
    expect(screen.getByTestId('fleet-plugin-machine-failed-hint')).toBeInTheDocument();
    expect(document.body).not.toHaveTextContent(/on its way|Waiting for capacity/);
    // The lost server's own hardware is not shown as this machine's.
    expect(document.body).not.toHaveTextContent('7 cores');
    expect(screen.queryByTestId('fleet-plugin-server-front')).toBeNull();
    expect(document.body).not.toHaveTextContent('Dedicated to you since');
  });
});

// Every machine word reads as the customer word on the machine page, the same
// word the staff Machines page shows beside its own (provider wording.test).
describe.each(Object.keys(MACHINE_WORDS) as MachineWordKey[])('machine word %s on its page', (key) => {
  it('shows the customer word from the shared table', () => {
    const raw = fixtureMachine(key);
    // Fleet writes the OS status once the server is the machine's.
    const os = key === 'ready' ? { operatingSystem: { state: 'NotInstalled' } } : {};
    mockResult({ data: toMachineDetail({ ...raw, status: { ...raw.status, ...os } }) });
    renderPage(`m-${key}`);
    // Ready says too little here: the page says what the customer can do, or only that the server is theirs.
    const own: Partial<Record<string, string>> = { ready: PAGE.readyForSystem, allocated: PAGE.assigned.Unknown };
    const word = own[key] ?? MACHINE_WORDS[key].customer;
    expect(screen.getByTestId('fleet-plugin-machine-status').textContent).toBe(word);
  });
});

describe('MachineDetail', () => {
  it('shows a machine whose status is partly written', () => {
    const partial = { ...FIXTURE_MACHINES[3], status: { ...FIXTURE_MACHINES[3].status, requestedHardware: {}, allocatedHardware: {}, placement: {}, power: {}, network: { interfaces: [{ name: 'primary' }, {}] } } } as RawMachine;
    mockResult({ data: toMachineDetail(partial) });
    renderPage('web-1');
    const [primary] = within(screen.getByTestId('fleet-plugin-network')).getAllByTestId('fleet-port');
    expect(primary).toHaveTextContent(/^primaryNot connected/);
    expect(within(screen.getByTestId('fleet-plugin-network')).getAllByTestId('fleet-port')).toHaveLength(1);
    expect(screen.getByTestId('fleet-plugin-hardware-pending')).toBeInTheDocument();
  });

  it('says the hardware is not reported yet, and still offers power, once a server is assigned', () => {
    const raw = { ...FIXTURE_MACHINES[0], status: { ...FIXTURE_MACHINES[0].status, allocatedHardware: { hardware: {} } } };
    mockResult({ data: toMachineDetail(raw) });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-hardware-pending')).toHaveTextContent("The server's hardware isn't reported yet");
    expect(screen.getByTestId('fleet-plugin-figure-processor')).toHaveTextContent('24 coresamd64 · Requested');
    expect(screen.getByTestId('fleet-plugin-figure-memory')).toHaveTextContent('Requested');
    expect(openMenu('power')).toContain('Power on');
  });

  it('keeps the machine when a refresh fails, and says so', () => {
    mockResult({ data: toMachineDetail(FIXTURE_MACHINES[0]), error: new ApiError(500, 'x') });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-machine-server')).toBeInTheDocument();
    expect(screen.getByTestId('fleet-plugin-refresh-failed')).toHaveTextContent("Couldn't refresh this machine. This may be out of date.");
    expect(screen.queryByTestId('fleet-plugin-error')).toBeNull();
  });

  it.each([
    [404, 'fleet-plugin-machine-not-found'],
    [403, 'fleet-plugin-restricted'],
  ])('hides the machine last read on a %i', (status, shown) => {
    mockResult({ data: toMachineDetail(FIXTURE_MACHINES[0]), error: new ApiError(status, 'x') });
    renderPage();
    expect(screen.getByTestId(shown)).toBeInTheDocument();
    expect(screen.queryByTestId('fleet-plugin-machine-server')).toBeNull();
    expect(screen.queryByTestId('fleet-plugin-more-menu')).toBeNull();
  });

  it('links back to the machines list', () => {
    mockResult({ isLoading: true });
    renderPage();
    expect(screen.getByRole('link', { name: 'Machines' })).toHaveAttribute(
      'href',
      '/project/p1/services/metal-datumapis-com'
    );
    expect(screen.getByTestId('fleet-plugin-loading')).toBeInTheDocument();
  });

  it('shows a not-found state on a 404', () => {
    mockResult({ error: new ApiError(404, 'not found') });
    renderPage('gone');
    expect(screen.getByTestId('fleet-plugin-machine-not-found')).toBeInTheDocument();
  });

  it('shows the restricted state on a 403', () => {
    mockResult({ error: new ApiError(403, 'forbidden') });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-restricted')).toBeInTheDocument();
  });

  it('shows the server, and the request in the details, for a ready machine', () => {
    mockResult({ data: toMachineDetail(FIXTURE_MACHINES[0]) });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-figure-processor')).toHaveTextContent('Processor24 cores');
    expect(screen.getByTestId('fleet-plugin-figure-memory')).toHaveTextContent('Memory128 GiBDedicated to this machine');
    expect(screen.getByTestId('fleet-plugin-figure-storage')).toHaveTextContent('Not reported');
    const details = screen.getByTestId('fleet-plugin-machine-details');
    expect(details).toHaveTextContent('Classstandard-metal');
    // The figures above already say these.
    expect(details).not.toHaveTextContent(/Processor|Ports|cores/);
    expect(details).toHaveTextContent('Locationus-central-1');
    expect(screen.queryByTestId('fleet-plugin-machine-hold')).toBeNull();
  });

  it('says where the machine is, and no longer since when it is dedicated', () => {
    mockResult({ data: toMachineDetail(FIXTURE_MACHINES[0]) });
    renderPage();
    expect(screen.getAllByText(/^us-central-1$/)[0].closest('[data-testid="fleet-plugin-machine-details"]')).toBeNull();
    expect(screen.queryByText(/Dedicated to you since/)).toBeNull();
  });

  it('states power in the details, with how old the reading is', () => {
    mockResult({ data: toMachineDetail(FIXTURE_MACHINES[0]) });
    renderPage();
    const power = within(screen.getByTestId('fleet-plugin-machine-details')).getByTestId('fleet-power');
    expect(power).toHaveTextContent(/^Off· 1 minute ago$/);
    expect(power).not.toHaveAttribute('data-stale');
  });

  it('lists each port with its network and addresses, and marks only one that is not attached yet', async () => {
    mockResult({ data: toMachineDetail(FIXTURE_MACHINES[3]) });
    renderPage('web-1');
    const [primary, storage] = within(screen.getByTestId('fleet-plugin-network')).getAllByTestId('fleet-port');
    expect(primary).toHaveTextContent(/^primaryproduction192\.0\.2\.10Copy2001:db8::10Copy$/);
    expect(within(primary).queryByTestId('fleet-port-mark')).toBeNull();
    expect(within(primary).getByRole('button', { name: 'Copy 192.0.2.10' })).toBeInTheDocument();
    const mark = within(storage).getByTestId('fleet-port-mark');
    expect(mark).toHaveTextContent('Connecting');
    fireEvent.focus(mark.parentElement as HTMLElement);
    expect(await screen.findAllByText("The network hasn't given this port its addresses yet.")).not.toHaveLength(0);
    expect(screen.queryByText(/default\//)).toBeNull();
    // Why it is not ready yet, which the removed progress steps used to say.
    expect(screen.getByTestId('fleet-plugin-machine-hold')).toHaveTextContent(/^Network: /);
  });

  it('marks an accepted profile that differs from the request', () => {
    const raw = FIXTURE_MACHINES[0];
    mockResult({
      data: toMachineDetail({ ...raw, status: { ...raw.status, acceptedProfileRef: { name: 'other-profile' } } }),
    });
    renderPage();
    const details = screen.getByTestId('fleet-plugin-machine-details');
    expect(details).toHaveTextContent('Machine typeother-profile');
    expect(within(details).getByText(`Differs from the requested ${raw.spec.machineProfileRef.name}`)).toHaveClass('fleet-warn');
  });

  it('says why a machine waits, with what was requested', () => {
    mockResult({ data: toMachineDetail(FIXTURE_MACHINES[1]) });
    renderPage('build-runner');
    const hold = screen.getByTestId('fleet-plugin-machine-hold');
    expect(within(hold).getByText('Waiting for capacity')).toBeInTheDocument();
    expect(hold).toHaveTextContent(PAGE.hold.waiting);
    expect(within(hold).getByTestId('fleet-plugin-machine-elapsed')).toHaveTextContent('so far');
    expect(screen.getByTestId('fleet-plugin-figure-memory')).toHaveTextContent('128 GiBRequested');
    expect(screen.getByTestId('fleet-plugin-server-front')).toHaveAccessibleName(/lights off$/);
    expect(screen.queryByText('Unknown')).toBeNull();
  });

  it('shows no internal wording', () => {
    for (const [raw, name] of [
      [FIXTURE_MACHINES[0], 'example'],
      [FIXTURE_MACHINES[1], 'build-runner'],
      [FIXTURE_MACHINES[3], 'web-1'],
    ] as const) {
      mockResult({ data: toMachineDetail(raw) });
      const { unmount } = renderPage(name);
      const text = document.body.textContent ?? '';
      for (const word of ['Bound', 'Accepted profile', 'allocation', 'binding', 'bind ', 'Installation', 'conditions', 'RequestResolved', 'Bare-metal machine']) {
        expect(text).not.toContain(word);
      }
      unmount();
    }
  });

  it('shows the creation time', () => {
    mockResult({ data: toMachineDetail(FIXTURE_MACHINES[0]) });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-machine-details')).toHaveTextContent(/Created5 Nov( 2026)?, \d\d:\d\d/);
  });

  it('uses the same Release icon as the list row', () => {
    mockResult({ data: toMachineDetail(FIXTURE_MACHINES[0]) });
    renderPage();
    openMenu('more');
    expect(screen.getByRole('menuitem', { name: 'Release' }).querySelector('svg')).toHaveClass('lucide-trash-2');
  });

  it('shows when a releasing machine was deleted', () => {
    mockResult({ data: toMachineDetail(FIXTURE_MACHINES[2]) });
    renderPage('old-worker');
    expect(screen.getByText(/Releasing since/)).toBeInTheDocument();
    expect(screen.queryByText(/Dedicated to you since/)).toBeNull();
  });

  it('hides Release once the machine is already releasing', () => {
    mockResult({ data: toMachineDetail(FIXTURE_MACHINES[2]) });
    renderPage('old-worker');
    expect(screen.queryByTestId('fleet-plugin-more-menu')).toBeNull();
  });

  it('releases only after the machine name is typed', async () => {
    releaseMock.mockResolvedValue();
    mockResult({ data: toMachineDetail(FIXTURE_MACHINES[0]) });
    renderPage();
    choose('more', 'Release');

    const dialog = await screen.findByRole('dialog');
    const confirm = within(dialog).getByRole('button', { name: 'Release' });
    expect(confirm).toBeDisabled();
    fireEvent.change(within(dialog).getByRole('textbox'), { target: { value: 'example' } });
    expect(confirm).toBeEnabled();
    fireEvent.click(confirm);

    expect(useReleaseMock).toHaveBeenCalledWith('p1');
    await waitFor(() => expect(releaseMock).toHaveBeenCalledWith('example'));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(toast.success).toHaveBeenCalledWith('Releasing machine example');
  });

  it('keeps the dialog open and explains a forbidden release', async () => {
    releaseMock.mockRejectedValue(new ApiError(403, 'machines "example" is forbidden'));
    mockResult({ data: toMachineDetail(FIXTURE_MACHINES[0]) });
    renderPage();
    choose('more', 'Release');
    const dialog = await screen.findByRole('dialog');
    fireEvent.change(within(dialog).getByRole('textbox'), { target: { value: 'example' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Release' }));

    await waitFor(() =>
      expect(toast.error).toHaveBeenCalledWith(
        "You don't have permission to release machines in this project."
      )
    );
    expect(screen.getByRole('dialog')).toBeInTheDocument();
  });
});

// Condition messages are operator text and can describe other tenants'
// capacity, so none may reach the page, its attributes or any tooltip.
describe('MachineDetail condition text', () => {
  const MESSAGES = [
    'The only synthetic machine is allocated to another consumer.',
    'Accepted by admission for tenant-b.',
    'Private custody contains the exclusive binding.',
    'Interface storage is waiting for an address.',
    'Held for tenant-c.',
  ];
  const leaky: RawMachine = {
    ...FIXTURE_MACHINES[3],
    status: {
      ...FIXTURE_MACHINES[3].status,
      conditions: [
        { type: 'Accepted', status: 'True', reason: 'UnmappedAdmission', message: MESSAGES[1] },
        { type: 'Bound', status: 'True', reason: 'ExclusiveBinding', message: MESSAGES[2] },
        // A reason that is itself message text must not reach a tooltip either.
        { type: 'NetworkReady', status: 'False', reason: MESSAGES[4], message: MESSAGES[3] },
        { type: 'Ready', status: 'False', reason: 'InsufficientCapacity', message: MESSAGES[0] },
        { type: 'RequestResolved', status: 'True', reason: 'Resolved', message: MESSAGES[0] },
      ],
    },
  };

  // Radix renders tooltip content only while open, and one at a time: focus
  // each trigger in turn and collect the page's HTML with it open.
  async function withEveryTooltip(): Promise<string[]> {
    const pages: string[] = [];
    for (const trigger of document.querySelectorAll('[data-slot="tooltip-trigger"]')) {
      await act(async () => {
        fireEvent.focus(trigger);
      });
      if (document.querySelector('[data-slot="tooltip-content"]')) pages.push(document.documentElement.outerHTML);
      await act(async () => {
        fireEvent.blur(trigger);
      });
    }
    return pages;
  }

  function expectNoMessages(html = document.documentElement.outerHTML) {
    for (const message of [...MESSAGES, ...MESSAGES.map((m) => m.replaceAll('"', '&quot;'))]) {
      expect(html).not.toContain(message);
    }
  }

  for (const [label, raw, name] of [
    ['waiting fixture', FIXTURE_MACHINES[1], 'build-runner'],
    ['messages on every condition', leaky, 'web-1'],
  ] as const) {
    it(`renders no raw message for ${label}, including tooltips`, async () => {
      mockResult({ data: toMachineDetail(raw) });
      renderPage(name);
      expectNoMessages();
      const opened = await withEveryTooltip();
      expect(opened.length).toBeGreaterThan(0);
      opened.forEach((html) => expectNoMessages(html));
    });
  }

  it('offers an unmapped token reason only as a tooltip', async () => {
    // The first condition that is not True is the one the page explains.
    const conditions = leaky.status?.conditions?.map((c) => (c.type === 'Accepted' ? { ...c, status: 'Unknown' as const } : c));
    mockResult({ data: toMachineDetail({ ...leaky, status: { ...leaky.status, conditions } }) });
    renderPage('web-1');
    expect(screen.getByTestId('fleet-plugin-machine-hold')).toHaveTextContent('In progress');
    expect(document.body.textContent).not.toContain('UnmappedAdmission');
    const opened = await withEveryTooltip();
    expect(opened.some((html) => html.includes('UnmappedAdmission'))).toBe(true);
  });
});
