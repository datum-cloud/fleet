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

  it.each(fixtureMachines.list().map(({ metadata }) => metadata.name))('%s offers and suggests none', (name) => {
    open(name);
    expect(screen.queryByRole('button', { name: /install|try again/i })).toBeNull();
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(chip()).not.toBe(PAGE.readyForSystem);
    expect(document.body).not.toHaveTextContent(/install an operating system|pick an image|to install,|choose another|try again/i);
    expect(document.querySelector('.fleet-next')).toBeNull();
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

  it("adds the release erase's step, unless the chip already says it", () => {
    open('os-releasing');
    expect(screen.getByTestId('fleet-plugin-os-card')).not.toHaveTextContent(ERASE_STEP_WORDS.Erasing.customer);
    cleanup();
    open('os-releasing', { eraseStep: ERASE_STEP_WORDS.Verifying.customer });
    expect(screen.getByTestId('fleet-plugin-os-card')).toHaveTextContent(ERASE_STEP_WORDS.Verifying.customer);
  });

  it('marks the last failed install beside the state, and says how it ended as text', () => {
    open('os-reinstall-failed');
    const slot = screen.getByTestId('fleet-plugin-os-card');
    expect(within(slot).getByTestId('fleet-os-status')).toHaveAttribute('data-state', 'Installed');
    expect(within(slot).getByTestId('fleet-last-install')).toHaveClass('fleet-bad');
    expect(within(slot).getByTestId('fleet-plugin-os-last-attempt')).toHaveTextContent(INSTALL_RESULT_WORDS.Failed.customer);
  });

  it('shows the steps of an install that runs, and none of one that ended', () => {
    open('os-starting');
    expect(within(screen.getByTestId('fleet-plugin-os-card')).getByRole('list')).toBeInTheDocument();
    cleanup();
    open('os-installed');
    expect(within(screen.getByTestId('fleet-plugin-os-card')).queryByRole('list')).toBeNull();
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
    expect(figure('network').textContent).toBe('Network4 ports');
    expect(screen.getByRole('img', { name: /lights off$/ })).not.toHaveAttribute('data-lit');
  });

  it('gives the login address, or says when one comes, only when true', () => {
    for (const [name, text] of [
      ['os-installed', 'Network4 ports203.0.113.7'],
      ['os-none', 'Network4 portsAddress set at first boot'],
      ['os-reinstall-lost', 'Network4 ports'],
      ['os-existing-system', 'Network4 ports'],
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
