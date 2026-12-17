import MachineDetail from './machine-detail';
import * as api from '../lib/api';
import { ApiError } from '../lib/api';
import { FIXTURE_CLASSES, FIXTURE_MACHINES, FIXTURE_PROFILES } from '../lib/fixtures';
import { toCatalog, toMachineDetail, type RawMachine } from '../types';
import { MACHINE_WORDS, POWER_REQUEST_WORDS, type MachineWordKey } from '../../../shared/wording';
import { fixtureMachine } from '../../../shared/wording-fixtures';
import { toast } from '@datum-cloud/datum-ui/toast';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router';
import { beforeEach, describe, expect, it, vi } from 'vitest';

vi.mock('../lib/api', async () => {
  const actual = await vi.importActual<typeof api>('../lib/api');
  return { ...actual, useMachine: vi.fn(), useReleaseMachine: vi.fn(), useCatalog: vi.fn(), useSetMachinePower: vi.fn(), useRestartMachine: vi.fn() };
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
});

async function typeAndConfirm(button: string, name: string) {
  fireEvent.click(screen.getByRole('button', { name: button }));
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
  const withPower = (intent: 'On' | 'Off' | undefined, observed: 'On' | 'Off' | 'Unknown'): RawMachine => ({
    ...example,
    spec: { ...example.spec, ...(intent && { powerState: intent }) },
    status: { ...example.status, power: { state: observed } },
  });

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
    expect(screen.queryByRole('button', { name: 'Power on' })).toBeNull();
    await typeAndConfirm('Power off', 'example');
    expect(powerMock).toHaveBeenLastCalledWith({ name: 'example', state: 'Off' });
  });

  it('offers Off while a requested power on is still on its way', () => {
    mockResult({ data: toMachineDetail(withPower('On', 'Off')) });
    renderPage();
    expect(screen.getByRole('button', { name: 'Power off' })).toBeInTheDocument();
    expect(screen.getByTestId('fleet-plugin-power')).toHaveAttribute('aria-label', 'off, requested on');
  });

  // Requested On, reported Off is the normal wait while a server starts.
  it('shows a requested state not reported yet as pending, never as a failure', async () => {
    mockResult({ data: toMachineDetail(withPower('On', 'Off')) });
    renderPage();
    const note = screen.getByTestId('fleet-plugin-power-request');
    expect(note).toHaveAttribute('data-state', 'pending');
    expect(note).toHaveTextContent(`${POWER_REQUEST_WORDS.pending.customer}. ${POWER_REQUEST_WORDS.pending.sentence}`);
    expect(screen.getAllByTestId('fleet-plugin-power-button')).toHaveLength(1);
    fireEvent.click(screen.getByRole('button', { name: 'Power off' }));
    const dialog = await screen.findByRole('dialog');
    expect(dialog).toHaveTextContent(POWER_REQUEST_WORDS.pending.sentence);
    expect(dialog).not.toHaveTextContent(/failed|ask again|unknown/i);
  });

  it('shows reported power Unknown as unknown, never as a state to power to', async () => {
    mockResult({ data: toMachineDetail(withPower('On', 'Unknown')) });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-power-request')).toHaveAttribute('data-state', 'unknown');
    fireEvent.click(screen.getByRole('button', { name: 'Power off' }));
    const dialog = await screen.findByRole('dialog');
    expect(dialog).toHaveTextContent(POWER_REQUEST_WORDS.unknown.sentence);
    expect(dialog).not.toHaveTextContent(/power the machine unknown|ask again/i);
  });

  it('offers Power on and Power off to ask again once a request is confirmed failed', async () => {
    powerMock.mockResolvedValue();
    mockResult({ data: { ...toMachineDetail(withPower('On', 'Off')), powerFailed: true } });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-power-request')).toHaveTextContent(POWER_REQUEST_WORDS.failed.sentence);
    expect(screen.getAllByTestId('fleet-plugin-power-button').map((b) => b.textContent)).toEqual(['Power on', 'Power off']);
    await typeAndConfirm('Power on', 'example');
    expect(powerMock).toHaveBeenLastCalledWith({ name: 'example', state: 'On' });
  });

  it('keeps the dialog open and explains a forbidden power change', async () => {
    powerMock.mockRejectedValue(new ApiError(403, 'machines "example" is forbidden'));
    mockResult({ data: toMachineDetail(withPower(undefined, 'Off')) });
    renderPage();
    fireEvent.click(screen.getByRole('button', { name: 'Power on' }));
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
      expect(screen.queryByTestId('fleet-plugin-power-button')).toBeNull();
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
      expect(screen.queryByTestId('fleet-plugin-restart-button')).toBeNull();
      unmount();
    }
  });

  it('offers neither Reinstall nor Console until their APIs exist', () => {
    mockResult({ data: toMachineDetail(example) });
    renderPage();
    expect(screen.queryByRole('button', { name: /Reinstall|Console/ })).toBeNull();
    expect(screen.queryByText(/Reinstall|Console/)).toBeNull();
  });
});

describe('MachineDetail install steps', () => {
  it('shows Installing OS as the current step while the install runs, with elapsed time', () => {
    vi.useFakeTimers({ now: new Date('2026-12-08T09:09:00Z'), toFake: ['Date'] });
    try {
      const installing = FIXTURE_MACHINES.find((m) => m.metadata.name === 'train-03') as RawMachine;
      mockResult({ data: toMachineDetail(installing) });
      renderPage('train-03');
      const step = screen.getByTestId('fleet-plugin-step-Installed');
      expect(step).toHaveAttribute('data-state', 'current');
      expect(within(step).getByText('Installing OS')).toBeInTheDocument();
      expect(screen.getByTestId('fleet-plugin-step-Ready')).toHaveAttribute('data-state', 'upcoming');
      expect(screen.getByTestId('fleet-plugin-machine-elapsed')).toHaveTextContent('9 min elapsed');
    } finally {
      vi.useRealTimers();
    }
  });

  it('says what to do when a request is refused, never the message', () => {
    mockResult({ data: toMachineDetail(fixtureMachine('rejected')) });
    renderPage('m-rejected');
    expect(screen.getByTestId('fleet-plugin-step-Accepted')).toHaveAttribute('data-state', 'failed');
    expect(screen.getByTestId('fleet-plugin-machine-failed-hint')).toHaveTextContent('contact support');
  });
});

// Every machine word reads as the customer word on the machine page, the same
// word the staff Machines page shows beside its own (provider wording.test).
describe.each(Object.keys(MACHINE_WORDS) as MachineWordKey[])('machine word %s on its page', (key) => {
  it('shows the customer word from the shared table', () => {
    mockResult({ data: toMachineDetail(fixtureMachine(key)) });
    renderPage(`m-${key}`);
    const chip = within(screen.getByTestId('fleet-plugin-machine-overview')).getByTestId('fleet-plugin-machine-status');
    expect(chip.textContent?.startsWith(MACHINE_WORDS[key].customer)).toBe(true);
  });
});

describe('MachineDetail', () => {
  it('shows a machine whose status is partly written', () => {
    const partial = { ...FIXTURE_MACHINES[3], status: { ...FIXTURE_MACHINES[3].status, requestedHardware: {}, allocatedHardware: {}, placement: {}, power: {}, network: { interfaces: [{ name: 'primary' }, {}] } } } as RawMachine;
    mockResult({ data: toMachineDetail(partial) });
    renderPage('web-1');
    const primary = screen.getByTestId('fleet-plugin-interface-primary');
    expect(primary).toHaveTextContent('No address');
    expect(primary.querySelectorAll('dd > *')).toHaveLength(1);
    expect(screen.getByTestId('fleet-plugin-interface-1')).toHaveTextContent('Unnamed interface');
    expect(screen.getByTestId('fleet-plugin-machine-hardware')).toHaveTextContent('Pending');
  });

  it('says the hardware is not reported yet, and still offers power, once a server is assigned', () => {
    const raw = { ...FIXTURE_MACHINES[0], status: { ...FIXTURE_MACHINES[0].status, allocatedHardware: { hardware: {} } } };
    mockResult({ data: toMachineDetail(raw) });
    renderPage();
    expect(within(screen.getByTestId('fleet-plugin-machine-hardware')).getByLabelText("Pending: The server's hardware isn't reported yet.")).toBeInTheDocument();
    expect(screen.getByTestId('fleet-plugin-power-button')).toBeInTheDocument();
  });

  it('keeps the machine when a refresh fails, and says so', () => {
    mockResult({ data: toMachineDetail(FIXTURE_MACHINES[0]), error: new ApiError(500, 'x') });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-machine-overview')).toBeInTheDocument();
    expect(screen.getByRole('status')).toHaveTextContent("Couldn't refresh this machine. This may be out of date.");
    expect(screen.queryByTestId('fleet-plugin-error')).toBeNull();
  });

  it.each([
    [404, 'fleet-plugin-machine-not-found'],
    [403, 'fleet-plugin-restricted'],
  ])('hides the machine last read on a %i', (status, shown) => {
    mockResult({ data: toMachineDetail(FIXTURE_MACHINES[0]), error: new ApiError(status, 'x') });
    renderPage();
    expect(screen.getByTestId(shown)).toBeInTheDocument();
    expect(screen.queryByTestId('fleet-plugin-machine-overview')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Release' })).toBeNull();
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

  it('shows the request, the hardware and every step done for a ready machine', () => {
    mockResult({ data: toMachineDetail(FIXTURE_MACHINES[0]) });
    renderPage();
    const request = screen.getByTestId('fleet-plugin-machine-request');
    expect(within(request).getByText('standard-metal')).toBeInTheDocument();
    const hardware = screen.getByTestId('fleet-plugin-machine-hardware');
    expect(within(hardware).getByText('2 sockets / 24 cores / 48 threads · amd64')).toBeInTheDocument();
    expect(within(screen.getByTestId('fleet-plugin-machine-network')).getByText('None requested')).toBeInTheDocument();
    expect(within(screen.getByTestId('fleet-plugin-machine-overview')).getByTestId('fleet-plugin-machine-status')).toHaveTextContent(
      'Ready · powered off'
    );
    for (const type of ['Accepted', 'Bound', 'NetworkReady', 'Ready']) {
      expect(screen.getByTestId(`fleet-plugin-step-${type}`)).toHaveAttribute('data-state', 'done');
    }
    expect(within(screen.getByTestId('fleet-plugin-step-Ready')).getByText('Handed over')).toBeInTheDocument();
    expect(within(screen.getByTestId('fleet-plugin-step-Bound')).getByText('Server assigned')).toBeInTheDocument();
  });

  it('states power once, in the status chip', () => {
    mockResult({ data: toMachineDetail(FIXTURE_MACHINES[0]) });
    renderPage();
    expect(screen.getAllByText(/powered|^Power$|^Off$/)).toHaveLength(1);
    expect(screen.queryByText(/reported/)).toBeNull();
    expect(screen.queryByTestId('fleet-plugin-power')).not.toHaveAttribute('aria-label');
  });

  it('shows requested power in amber only when it differs from what was reported', () => {
    mockResult({ data: toMachineDetail(FIXTURE_MACHINES[3]) });
    renderPage('web-1');
    const power = screen.getByTestId('fleet-plugin-power');
    expect(power).toHaveAttribute('aria-label', 'off, requested on');
    expect(within(power).getByText('→ on')).toHaveClass('fleet-warn');
  });

  it('puts addresses first in the network card and marks an interface that is not ready', () => {
    mockResult({ data: toMachineDetail(FIXTURE_MACHINES[3]) });
    renderPage('web-1');
    const primary = screen.getByTestId('fleet-plugin-interface-primary');
    expect(within(primary).getByText('192.0.2.10')).toBeInTheDocument();
    expect(within(primary).getByText('production')).toBeInTheDocument();
    expect(within(primary).queryByRole('img', { name: 'Not ready' })).toBeNull();
    const storage = screen.getByTestId('fleet-plugin-interface-storage');
    expect(within(storage).getByRole('img', { name: 'Not ready' })).toBeInTheDocument();
    expect(within(storage).getByText('No address')).toBeInTheDocument();
    expect(screen.queryByText(/default\//)).toBeNull();
  });

  it('marks an accepted profile that differs from the request', () => {
    const raw = FIXTURE_MACHINES[0];
    mockResult({
      data: toMachineDetail({ ...raw, status: { ...raw.status, acceptedProfileRef: { name: 'other-profile' } } }),
    });
    renderPage();
    const hardware = screen.getByTestId('fleet-plugin-machine-hardware');
    expect(within(hardware).getByText('other-profile')).toHaveClass('fleet-warn');
    expect(within(hardware).queryByText(/Accepted/)).toBeNull();
  });

  it('says waiting once in the hardware card and shows later steps as upcoming', () => {
    mockResult({ data: toMachineDetail(FIXTURE_MACHINES[1]) });
    renderPage('build-runner');
    expect(within(screen.getByTestId('fleet-plugin-machine-overview')).getByText('Waiting for capacity')).toBeInTheDocument();
    expect(within(screen.getByTestId('fleet-plugin-machine-hardware')).getByText('Waiting')).toBeInTheDocument();
    const bound = screen.getByTestId('fleet-plugin-step-Bound');
    expect(bound).toHaveAttribute('data-state', 'current');
    expect(within(bound).getByText('Waiting for capacity')).toBeInTheDocument();
    for (const type of ['NetworkReady', 'Ready']) {
      const step = screen.getByTestId(`fleet-plugin-step-${type}`);
      expect(step).toHaveAttribute('data-state', 'upcoming');
      expect(step.textContent).toBe(step.querySelector('.text-sm')?.textContent);
    }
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
    expect(screen.getByText(/^Created/)).toBeInTheDocument();
  });

  it('uses the same Release icon as the list row', () => {
    mockResult({ data: toMachineDetail(FIXTURE_MACHINES[0]) });
    renderPage();
    expect(screen.getByRole('button', { name: 'Release' }).querySelector('svg')).toHaveClass('lucide-trash-2');
  });

  it('shows when a releasing machine was deleted', () => {
    mockResult({ data: toMachineDetail(FIXTURE_MACHINES[2]) });
    renderPage('old-worker');
    expect(screen.getByText(/^Releasing since/)).toBeInTheDocument();
    expect(screen.queryByText(/^Created/)).toBeNull();
  });

  it('hides Release once the machine is already releasing', () => {
    mockResult({ data: toMachineDetail(FIXTURE_MACHINES[2]) });
    renderPage('old-worker');
    expect(screen.queryByRole('button', { name: 'Release' })).toBeNull();
  });

  it('releases only after the machine name is typed', async () => {
    releaseMock.mockResolvedValue();
    mockResult({ data: toMachineDetail(FIXTURE_MACHINES[0]) });
    renderPage();
    fireEvent.click(screen.getByRole('button', { name: 'Release' }));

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
    fireEvent.click(screen.getByRole('button', { name: 'Release' }));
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
      expect(opened.length).toBeGreaterThan(3);
      opened.forEach((html) => expectNoMessages(html));
    });
  }

  it('offers an unmapped token reason only as a tooltip', async () => {
    mockResult({ data: toMachineDetail(leaky) });
    renderPage('web-1');
    const accepted = screen.getByTestId('fleet-plugin-step-Accepted');
    expect(within(accepted).getByText('Done')).toBeInTheDocument();
    expect(accepted.textContent).not.toContain('UnmappedAdmission');
    const opened = await withEveryTooltip();
    expect(opened.some((html) => html.includes('UnmappedAdmission'))).toBe(true);
  });
});
