// The parts of the machine's page that read the fixtures as a whole: the
// status chip, the server drawing, the readings and the history.

import MachineDetail from './machine-detail';
import * as api from '../lib/api';
import { ApiError } from '../lib/api';
import { FIXTURE_CLASSES, FIXTURE_PROFILES, fixtureMachines } from '../lib/fixtures';
import { FIXTURE_IMAGES, fixtureInstallList } from '../lib/install-fixtures';
import { toImage, toInstall } from '../installs';
import { toCatalog, toMachineDetail } from '../types';
import { ERASE_STEP_WORDS, INSTALL_RESULT_WORDS, INSTALL_WORDS, MACHINE_PAGE_WORDS as PAGE } from '../../../shared/wording';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

vi.mock('../lib/api', async () => ({
  ...(await vi.importActual<typeof api>('../lib/api')),
  useMachine: vi.fn(),
  useCatalog: vi.fn(),
  useInstalls: vi.fn(),
  useImages: vi.fn(),
}));

// The install flow is tested with installs on, whatever the page ships with.
const installs = vi.hoisted(() => ({ offered: true }));
vi.mock('../install-switch', () => ({
  get INSTALLS_OFFERED() {
    return installs.offered;
  },
}));

const machineOf = (name: string) => {
  const raw = fixtureMachines.list().find(({ metadata }) => metadata.name === name);
  if (!raw) throw new Error(`no fixture ${name}`);
  return toMachineDetail(raw);
};

function open(name: string, change: Partial<ReturnType<typeof machineOf>> = {}) {
  vi.mocked(api.useMachine).mockReturnValue({ data: { ...machineOf(name), ...change }, isLoading: false, error: null, refetch: vi.fn() } as never);
  return render(
    <QueryClientProvider client={new QueryClient()}>
      <MemoryRouter initialEntries={[`/project/p1/services/metal/${name}`]}>
        <Routes>
          <Route path="/project/:projectId/services/:serviceSlug/:machineName" element={<MachineDetail />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>
  );
}
const chip = () => screen.getByTestId('fleet-plugin-machine-status').textContent;
const figure = (name: string) => screen.getByTestId(`fleet-plugin-figure-${name}`);

beforeEach(() => {
  vi.mocked(api.useCatalog).mockReturnValue({ data: toCatalog(FIXTURE_CLASSES, FIXTURE_PROFILES) } as never);
  vi.mocked(api.useInstalls).mockReturnValue({ data: fixtureInstallList().map(toInstall), error: null } as never);
  vi.mocked(api.useImages).mockReturnValue({ data: FIXTURE_IMAGES.map(toImage), error: null } as never);
});
afterEach(() => {
  installs.offered = true;
  vi.restoreAllMocks();
});

describe('while no installs are offered', () => {
  beforeEach(() => (installs.offered = false));

  it.each(fixtureMachines.list().map(({ metadata }) => metadata.name))('%s offers its install only as a command', (name) => {
    open(name);
    const enabled = screen.queryAllByRole('button', { name: /^(install|reinstall|try again)/i }).filter((button) => !button.hasAttribute('disabled'));
    expect(enabled).toEqual([]);
    expect(screen.queryByRole('dialog')).toBeNull();
    for (const action of screen.queryAllByTestId('fleet-plugin-os-action')) {
      expect(action.querySelector('code')?.textContent).toMatch(new RegExp(`^datumctl metal (install|reinstall) ${name} --image \\S+ .*--project p1$`));
    }
  });

  it.each([
    ['os-none', 'install', 'datumctl metal install os-none --image <image> --ssh-key <your-key.pub> --project p1'],
    ['os-installed', 'reinstall', 'datumctl metal reinstall os-installed --image debian-12 --ssh-key <your-key.pub> --replaces os-installed-a1 --project p1'],
    ['os-reinstall-failed', 'retry', 'datumctl metal reinstall os-reinstall-failed --image debian-12 --ssh-key <your-key.pub> --replaces os-reinstall-failed-a1 --name os-reinstall-failed-a2-2 --project p1'],
    ['os-failed', 'reinstall', 'datumctl metal install os-failed --image debian-12 --ssh-key <your-key.pub> --name os-failed-a1-2 --project p1'],
    // The failed image is withdrawn, so the customer picks another.
    ['os-refused', 'install', 'datumctl metal install os-refused --image <image> --ssh-key <your-key.pub> --project p1'],
  ])('on %s shows the %s command as the command line takes it', (name, action, command) => {
    open(name);
    const place = screen.getByTestId('fleet-plugin-os-action');
    expect(place).toHaveAttribute('data-action', action);
    expect(within(place).getByRole('code', { hidden: true }) ?? null).toBeTruthy();
    expect(place.querySelector('code')?.textContent).toBe(command);
    // The label names the command shown, not the action behind it.
    const verb = command.split(' ')[2];
    const label = action === 'retry' ? 'Try again' : verb === 'install' ? 'Install operating system' : 'Reinstall';
    expect(place).toHaveTextContent(label);
    if (verb === 'install') expect(place).not.toHaveTextContent('Reinstall');
    expect(within(place).getByRole('button', { name: `Copy ${command}` })).toBeInTheDocument();
  });
});

describe('the status chip', () => {
  it.each([
    ['os-none', PAGE.readyForSystem],
    ['os-refused', PAGE.readyForSystem],
    ['os-failed', PAGE.assigned.On],
    ['os-installed', PAGE.running],
    ['os-reinstall-failed', PAGE.running],
    ['os-waiting', PAGE.assigned.On],
    ['os-reinstall-lost', PAGE.assigned.On],
    ['os-allocation-only', PAGE.assigned.Off],
    ['os-existing-system', PAGE.assigned.On],
    ['os-taken-back', 'Taken back'],
    ['os-server-taken-back', 'Taken back'],
    ['os-releasing', 'Releasing'],
    ['custody-lost', 'No server assigned'],
    ['rejected', 'Rejected'],
  ])('on %s says %s', (name, words) => {
    open(name);
    expect(chip()).toBe(words);
  });

  it.each(['Off', 'Unknown', undefined] as const)('does not say Running with power observed %s', (powerObserved) => {
    open('os-installed', { powerObserved });
    expect(chip()).toBe(PAGE.assigned[powerObserved ?? 'Unknown']);
  });

  it('calls for no install while the installs are not known', () => {
    for (const answer of [{ data: undefined, error: null }, { data: [], error: new ApiError(500, 'x') }]) {
      vi.mocked(api.useInstalls).mockReturnValue(answer as never);
      const { unmount } = open('os-none');
      expect(chip()).toBe(PAGE.assigned.On);
      unmount();
    }
  });
});

// Each of these reasons replaces the one that said nothing may be installed, or
// that the server ran a workload before. None has an Installation record.
describe('a machine that lost its server', () => {
  it.each([
    ['custody-lost', PAGE.hold.custodyLost],
    ['custody-lost-releasing', PAGE.hold.custodyLost],
    ['rejected', 'Over quota'],
    ['os-taken-back', PAGE.hold.reclaimed],
  ])('%s says so once, in the server card, and offers and claims nothing else', (name, why) => {
    open(name);
    expect(screen.getByTestId('fleet-plugin-machine-hold')).toHaveTextContent(PAGE.server.none);
    expect(screen.getByTestId('fleet-plugin-machine-hold')).toHaveTextContent(why);
    expect(screen.queryByTestId('fleet-plugin-os-card')).toBeNull();
    expect(screen.queryByRole('button', { name: /install|try again/i })).toBeNull();
    expect(document.body).not.toHaveTextContent(/not installed|dedicated to you|disk/i);
  });

  it('shows no OS of a server taken back, and records how its install ended', () => {
    open('os-server-taken-back');
    expect(screen.getByTestId('fleet-plugin-machine-hold')).toHaveTextContent(PAGE.server.none);
    expect(screen.getByTestId('fleet-plugin-machine-hold')).toHaveTextContent(PAGE.hold.reclaimed);
    expect(screen.queryByTestId('fleet-plugin-machine-elapsed')).toBeNull();
    expect(screen.queryByTestId('fleet-plugin-os-card')).toBeNull();
    expect(screen.getByTestId('fleet-plugin-machine-history')).toHaveTextContent(PAGE.history.ended('Debian 12', INSTALL_RESULT_WORDS.NotAccepted.customer));
  });

  it('shows no login of an earlier install, also while it is released', () => {
    const [install] = fixtureInstallList().filter(({ metadata }) => metadata.name.startsWith('os-installed')).map(toInstall);
    vi.mocked(api.useInstalls).mockReturnValue({ data: [{ ...install, machineUID: 'uid-lost' }], error: null } as never);
    for (const name of ['custody-lost', 'custody-lost-releasing']) {
      const { unmount } = open(name, { uid: 'uid-lost' });
      expect(screen.getByTestId('fleet-plugin-machine-history')).toHaveTextContent(PAGE.history.ended('Debian 12', INSTALL_RESULT_WORDS.Installed.customer));
      expect(document.body).not.toHaveTextContent(/ssh /);
      unmount();
    }
  });
});

describe('the OS slot', () => {
  it('keeps the OS status when the installs could not be read, and offers nothing', () => {
    vi.mocked(api.useInstalls).mockReturnValue({ data: undefined, error: new ApiError(500, 'x') } as never);
    open('os-installed');
    const slot = screen.getByTestId('fleet-plugin-os-card');
    expect(within(slot).getByTestId('fleet-os-status')).toHaveTextContent('Debian 12');
    expect(slot).toHaveTextContent("Couldn't refresh the operating system");
    expect(slot).not.toHaveTextContent(/ssh /);
    expect(within(slot).queryByRole('button', { name: /install|try again/i })).toBeNull();
  });

  it('says installs are not set up on a server held only as an allocation', () => {
    open('os-allocation-only');
    expect(screen.getByTestId('fleet-plugin-os-card')).toHaveTextContent(INSTALL_WORDS.unavailable);
    expect(screen.queryByTestId('fleet-os-status')).toBeNull();
  });

  it.each([
    ['os-installed', 'Installed', 'settled'],
    ['os-waiting', 'Waiting', 'waiting'],
    ['os-starting', 'Installing', 'working'],
    ['os-failed', 'Unknown', 'attention'],
    ['os-existing-system', 'ExistingSystem', 'settled'],
    ['os-releasing', 'Erasing', 'quiet'],
  ])('on %s shows the state %s, %s', (name, state, tone) => {
    open(name);
    const status = within(screen.getByTestId('fleet-plugin-os-card')).getByTestId('fleet-os-status');
    expect(status).toHaveAttribute('data-state', state);
    expect(status).toHaveAttribute('data-tone', tone);
  });

  it('lists the release erase as its four steps, and says the disks are erased only once proven', () => {
    open('os-releasing');
    const erase = screen.getByTestId('fleet-plugin-os-erase');
    expect(within(erase).getAllByTestId('fleet-step').map((step) => [step.textContent, step.getAttribute('data-state')])).toEqual([
      [`${ERASE_STEP_WORDS.Preparing.customer}: Done`, 'Done'],
      [`${ERASE_STEP_WORDS.StartingEraser.customer}: Done`, 'Done'],
      [`${ERASE_STEP_WORDS.Erasing.customer}: In progress`, 'Running'],
      [`${ERASE_STEP_WORDS.Verifying.customer}: Not started`, 'Pending'],
    ]);
    expect(screen.queryByTestId('fleet-plugin-disks-erased')).toBeNull();
    // Each drive shows its own erase, beside its bay.
    const drives = within(screen.getByTestId('fleet-plugin-storage')).getAllByTestId('fleet-drive');
    expect(drives.map((drive) => drive.textContent)).toEqual(['Bay 1960 GB NVMeErased1 minute ago', 'Bay 2960 GB NVMeErasing42%', 'Bay 33.84 TB NVMeWaiting to erase', 'Bay 43.84 TB NVMeWaiting to erase']);
    cleanup();
    open('release-erased');
    expect(screen.getByTestId('fleet-plugin-disks-erased')).toHaveTextContent('Disks erased');
    expect(within(screen.getByTestId('fleet-plugin-os-erase')).getAllByTestId('fleet-step').every((step) => step.getAttribute('data-state') === 'Done')).toBe(true);
    cleanup();
    // Before the wipe reports a step, no step is guessed.
    open('release-running');
    expect(screen.queryByTestId('fleet-plugin-os-erase')).toBeNull();
  });

  it('offers one thing next after a failure that may have changed the disk, and says why it is not Try again', () => {
    open('os-failed');
    const panel = within(screen.getByTestId('fleet-plugin-os-card')).getByTestId('fleet-outcome-facts');
    expect(within(panel).queryAllByRole('button', { name: /^try again/i })).toHaveLength(0);
    expect(within(panel).getAllByTestId('fleet-plugin-os-action')).toHaveLength(1);
    expect(within(panel).getByTestId('fleet-plugin-retry-refused')).toHaveTextContent(
      "Can't try the same install again because the disk may have changed, so only a request that replaces what is on it helps.",
    );
    // The step it stopped at reads neither as failed nor as a retry.
    const stopped = within(panel).getAllByTestId('fleet-step').find((step) => step.getAttribute('data-state') === 'Unknown');
    expect(stopped).toBeTruthy();
    expect(stopped?.querySelector('.lucide-rotate-ccw')).toBeNull();
    expect(stopped?.querySelector('.lucide-circle-stop')).not.toBeNull();
  });

  it('says how the last install ended once, as rows, with the step it stopped at red', () => {
    open('os-reinstall-failed');
    const slot = screen.getByTestId('fleet-plugin-os-card');
    expect(within(slot).getByTestId('fleet-os-status')).toHaveAttribute('data-state', 'Installed');
    // The panel says the ending, so the marker beside the state doesn't say it again.
    expect(within(slot).queryByTestId('fleet-last-install')).toBeNull();
    const panel = within(slot).getByTestId('fleet-outcome-facts');
    expect(within(panel).getAllByText(INSTALL_RESULT_WORDS.Failed.customer)).toHaveLength(1);
    expect(panel).toHaveTextContent("CauseThe server didn't start the installer.Disk");
    expect(panel).not.toHaveTextContent("On Datum's side");
    expect(panel).toHaveTextContent('DiskUnchanged');
    const failed = within(panel).getAllByTestId('fleet-step').find((step) => step.getAttribute('data-state') === 'Failed');
    expect(failed).toHaveTextContent('Starting the installer');
  });

  it('shows the marker beside the state when the failed install could not be read', () => {
    vi.mocked(api.useInstalls).mockReturnValue({ data: [], error: null } as never);
    open('os-reinstall-failed');
    const slot = screen.getByTestId('fleet-plugin-os-card');
    expect(within(slot).getByTestId('fleet-last-install')).toHaveClass('fleet-bad');
    expect(within(slot).queryByTestId('fleet-outcome-facts')).toBeNull();
  });

  it('shows the steps of an install that runs, and none for one that ended well', () => {
    open('os-starting');
    expect(within(screen.getByTestId('fleet-plugin-os-card')).getAllByTestId('fleet-step')).not.toHaveLength(0);
    cleanup();
    open('os-installed');
    expect(within(screen.getByTestId('fleet-plugin-os-card')).queryAllByTestId('fleet-step')).toHaveLength(0);
  });

  it('shows the five steps to come while an install waits', () => {
    open('os-queued');
    const steps = within(screen.getByTestId('fleet-plugin-os-card')).getAllByTestId('fleet-step');
    expect(steps).toHaveLength(5);
    expect(steps.every((step) => step.getAttribute('data-state') === 'Pending')).toBe(true);
  });

  it('shows the build change of a reinstall', () => {
    const machine = machineOf('os-reinstalled');
    open('os-reinstalled', {
      os: { ...machine.os!, state: 'Reinstalling', label: 'Reinstalling', tone: 'working', current: { ...machine.os!.current!, image: { name: 'ubuntu-24-04-20261201', label: 'Ubuntu 24.04', build: '1 Dec build' } }, attempt: { installation: 'x', image: { name: 'ubuntu-24-04-20261215', label: 'Ubuntu 24.04', build: '15 Dec build' } } },
    });
    expect(screen.getByTestId('fleet-plugin-os-build')).toHaveTextContent('1 Dec → 15 Dec build');
  });

  it("says why an install waits in the API's words", () => {
    open('os-waiting');
    expect(screen.getByTestId('fleet-plugin-os-card')).toHaveTextContent(/so far/);
  });
});

describe('a release Fleet reports', () => {
  it.each(['release-running', 'release-unproven', 'release-unproven-installed'])('says the disks are erased, and offers no login or install (%s)', (name) => {
    open(name);
    expect(chip()).toBe('Releasing');
    expect(within(screen.getByTestId('fleet-plugin-os-card')).getByTestId('fleet-os-status')).toHaveAttribute('data-state', 'Erasing');
    expect(document.body).not.toHaveTextContent(/not installed|ssh /i);
    expect(screen.queryByRole('button', { name: /install|try again/i })).toBeNull();
  });

  it.each(['release-blocked', 'release-blocked-installed', 'release-blocked-lost'])('says once that it is blocked and whom to ask (%s)', (name) => {
    open(name);
    expect(chip()).toBe('Releasing');
    expect(screen.getAllByText(INSTALL_WORDS.releaseBlocked)).toHaveLength(1);
    expect(screen.getByTestId('fleet-plugin-os-card')).toHaveTextContent(INSTALL_WORDS.releaseBlocked);
    expect(document.body).not.toHaveTextContent(/not installed/i);
    expect(screen.queryByRole('button', { name: /install|try again/i })).toBeNull();
  });
});

describe('a server that ran a workload before', () => {
  it.each(['AdoptedUnobserved', 'AdoptedNetworkNotAttached'])('is not being prepared (%s)', (reason) => {
    open('os-existing-system', {
      word: 'preparing',
      conditions: [
        { type: 'Accepted', status: 'True' },
        { type: 'Bound', status: 'True' },
        { type: 'NetworkReady', status: reason === 'AdoptedNetworkNotAttached' ? 'False' : 'True', reason },
        { type: 'Ready', status: 'Unknown', reason },
      ],
    });
    expect(chip()).toBe(PAGE.assigned.On);
    expect(document.body).not.toHaveTextContent(/preparing|in progress|so far|not installed/i);
  });
});

describe('the server', () => {
  it.each([
    ['drives-0', 0, 'no drives reported', 'Not reported'],
    ['drives-1', 1, '1 × 3.84 TB', '3.84 TB1 NVMe drive'],
    ['os-none', 6, '2 × 960 GB, 4 × 3.84 TB', '17.3 TB6 NVMe drives'],
    ['drives-12', 12, '12 × 3.84 TB', '46.1 TB12 NVMe drives'],
    ['drives-24', 24, '24 × 3.84 TB', '92.2 TB24 NVMe drives'],
  ])('draws %s with its %i drives', (name, count, label, storage) => {
    open(name);
    expect(screen.queryAllByTestId('fleet-plugin-server-bay')).toHaveLength(count);
    expect(screen.getByRole('img', { name: `Front of the server: ${label}, power on` })).toBeInTheDocument();
    expect(figure('storage')).toHaveTextContent(storage);
  });

  it('shows the figures of a real server without its padding or an invented speed', () => {
    open('os-allocation-only');
    expect(figure('processor')).toHaveTextContent('Processor128 coresAMD EPYC 9745');
    expect(figure('memory')).toHaveTextContent('Memory1,152 GiBDedicated to this machine');
    expect(figure('network').textContent).toBe('Network4 ports1 connected');
    expect(screen.getByRole('img', { name: /lights off$/ })).not.toHaveAttribute('data-lit');
  });

  it('counts the ports with a network attached', () => {
    for (const [name, text] of [
      ['os-installed', 'Network4 ports1 connected'],
      ['network-waiting', 'Network4 ports2 connected'],
      ['rejected', 'NetworkNot reported'],
    ]) {
      const { unmount } = open(name);
      expect(figure('network').textContent, name).toBe(text);
      unmount();
    }
  });

  it.each([
    ['Unknown', true],
    [undefined, true],
    ['On', false],
  ] as const)('lights the lights only when observed on (%s)', (powerObserved, dark) => {
    open('os-none', { powerObserved });
    expect(screen.getByTestId('fleet-plugin-server-front').hasAttribute('data-lit')).toBe(!dark);
  });
});

describe('the power menu', () => {
  it('is not offered for a server that was taken back, nor is a pending change', () => {
    open('os-taken-back', { powerObserved: 'Off' });
    expect(screen.getByTestId('fleet-plugin-more-menu')).toBeInTheDocument();
    expect(screen.queryByTestId('fleet-plugin-power-menu')).toBeNull();
    expect(screen.queryByTestId('fleet-plugin-power-request')).toBeNull();
  });
});

describe('the readings', () => {
  it.each(['os-installed', 'os-allocation-only', 'os-existing-system', 'os-releasing'])('are two empty places on %s, which has a server', (name) => {
    const text = (['On', 'Off'] as const).map((powerObserved) => {
      const { unmount } = open(name, { powerObserved });
      expect(screen.getByTestId('fleet-plugin-reading-power')).toHaveTextContent(/^Power drawMetrics coming soon$/);
      expect(screen.getByTestId('fleet-plugin-reading-fan')).toHaveTextContent(/^Fan speedMetrics coming soon$/);
      const section = screen.getByTestId('fleet-plugin-readings');
      expect(section).not.toHaveTextContent(/\d|sample|average|peak/i);
      expect(section.querySelector('svg, button, [role="tab"]')).toBeNull();
      const html = section.innerHTML;
      unmount();
      return html;
    });
    expect(text[0]).toBe(text[1]);
  });

  // Power is set here as if Fleet still reported it, so each card has to leave it out.
  it.each(['build-runner', 'awaiting-delivery', 'os-taken-back', 'os-server-taken-back', 'custody-lost', 'custody-lost-releasing', 'rejected'])(
    'are hidden on %s, which has no server, and no card shows its power',
    (name) => {
      open(name, { powerObserved: 'On', powerIntent: 'Off' });
      expect(screen.queryByTestId('fleet-plugin-readings')).toBeNull();
      expect(document.body).not.toHaveTextContent(/power|metrics coming soon|fan speed/i);
      expect(screen.queryByTestId('fleet-plugin-power')).toBeNull();
      expect(screen.queryByTestId('fleet-plugin-power-menu')).toBeNull();
      expect(screen.getByTestId('fleet-plugin-machine-server').querySelector('[data-lit]')).toBeNull();
      expect(screen.getByTestId('fleet-plugin-machine-details')).toBeInTheDocument();
    }
  );

  it('do not read a power state from a Machine without a server, in the list either', () => {
    const raw = fixtureMachines.list().find(({ metadata }) => metadata.name === 'os-taken-back');
    expect(raw?.status?.power?.state).toBe('On');
    expect(machineOf('os-taken-back').powerObserved).toBeUndefined();
    expect(machineOf('os-none').powerObserved).toBe('On');
  });
});

describe('the history card', () => {
  it('says it may be incomplete when the installs could not be read', () => {
    vi.mocked(api.useInstalls).mockReturnValue({ data: undefined, error: new ApiError(500, 'x') } as never);
    open('os-installed');
    const history = screen.getByTestId('fleet-plugin-machine-history');
    expect(within(history).getByRole('status')).toHaveTextContent('This may be incomplete.');
    expect(history).toHaveTextContent('Machine requested');
  });

  it('lists the installs with their image, and no note once they are read', () => {
    open('os-installed');
    const history = screen.getByTestId('fleet-plugin-machine-history');
    expect(within(history).queryByRole('status')).toBeNull();
    expect(within(history).getAllByRole('listitem')[0]).toHaveTextContent(PAGE.history.ended('Debian 12', INSTALL_RESULT_WORDS.Installed.customer));
  });
});
