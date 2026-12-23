// The parts of the machine's page that read the fixtures as a whole: the
// status chip, the server drawing, the readings and the history.

import MachineDetail from './machine-detail';
import { Readings } from '../components/readings';
import { scaleOf } from '../components/reading-chart';
import * as api from '../lib/api';
import { ApiError } from '../lib/api';
import { FIXTURE_CLASSES, FIXTURE_PROFILES, fixtureMachines } from '../lib/fixtures';
import { FIXTURE_IMAGES, fixtureInstallList } from '../lib/install-fixtures';
import * as readings from '../lib/readings';
import { toImage, toInstall } from '../installs';
import { toCatalog, toMachineDetail } from '../types';
import { INSTALL_WORDS, MACHINE_PAGE_WORDS as PAGE } from '../../../shared/wording';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { fireEvent, render, screen, within } from '@testing-library/react';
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

  it('keeps the charts and their sample mark', () => {
    open('os-none');
    expect(screen.getByTestId('fleet-plugin-sample-data')).toHaveTextContent('Sample data');
  });
});

describe('the status chip', () => {
  it.each([
    ['os-none', PAGE.readyForSystem],
    ['os-disk-changed', PAGE.readyForSystem],
    ['os-installed', PAGE.running],
    ['os-reinstall-failed', PAGE.running],
    ['os-waiting', PAGE.assigned.On],
    ['os-failed', PAGE.assigned.On],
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

  it('says why an install on it did not run, and to use another machine', () => {
    open('os-server-taken-back');
    expect(screen.getByTestId('fleet-plugin-machine-hold')).toHaveTextContent(PAGE.server.none);
    expect(screen.getByTestId('fleet-plugin-machine-hold')).toHaveTextContent(PAGE.hold.reclaimed);
    expect(screen.queryByTestId('fleet-plugin-machine-elapsed')).toBeNull();
    const slot = screen.getByTestId('fleet-plugin-os-card');
    expect(slot).toHaveTextContent('The provider took the server back before the install started. Nothing was installed. To install, use another machine.');
    expect(slot).not.toHaveTextContent(/disk|failed/i);
    expect(within(slot).queryByRole('button')).toBeNull();
    expect(screen.getByTestId('fleet-plugin-machine-history')).toHaveTextContent("Debian 12 install didn't run because the server was taken back");
  });

  it('shows no login of an earlier install, also while it is released', () => {
    const [install] = fixtureInstallList().filter(({ metadata }) => metadata.name.startsWith('os-installed')).map(toInstall);
    vi.mocked(api.useInstalls).mockReturnValue({ data: [{ ...install, machineUID: 'uid-lost' }], error: null } as never);
    for (const name of ['custody-lost', 'custody-lost-releasing']) {
      const { unmount } = open(name, { uid: 'uid-lost' });
      expect(screen.getByTestId('fleet-plugin-machine-history')).toHaveTextContent('Debian 12 installed');
      expect(document.body).not.toHaveTextContent(/ssh /);
      unmount();
    }
  });

  it('shows the slot again when the installs could not be read', () => {
    vi.mocked(api.useInstalls).mockReturnValue({ data: undefined, error: new ApiError(500, 'x') } as never);
    open('custody-lost');
    expect(screen.getByTestId('fleet-plugin-os-card')).toHaveTextContent("Couldn't load the operating system");
    expect(screen.getByTestId('fleet-plugin-os-card')).not.toHaveTextContent(PAGE.server.none);
  });
});

describe('a release Fleet cannot prove clean', () => {
  it('says only that the release goes on', () => {
    open('release-unproven');
    expect(chip()).toBe('Releasing');
    expect(screen.getByTestId('fleet-plugin-os-card')).toHaveTextContent(INSTALL_WORDS.releaseUnproven);
    expect(document.body).not.toHaveTextContent(/not installed/i);
    expect(screen.queryByRole('button', { name: /install|try again/i })).toBeNull();
  });

  it('keeps the login that an install record supports', () => {
    open('release-unproven-installed');
    expect(screen.getByTestId('fleet-plugin-os-card')).toHaveTextContent('ssh debian@203.0.113.7');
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
  it('start at 24 hours, carry the sample mark, and follow the range switch', async () => {
    open('os-installed');
    const section = screen.getByTestId('fleet-plugin-readings');
    expect(within(section).getByTestId('fleet-plugin-sample-data')).toHaveTextContent('Sample data');
    expect(within(section).getByRole('tablist', { name: 'Time range' })).toBeInTheDocument();
    expect(within(section).getByRole('tab', { selected: true })).toHaveTextContent('24 hours');
    expect(await within(section).findByRole('img', { name: /^Power draw, last 24 hours, sample data\. Now \d+ W, average \d+, peak \d+\.$/ })).toBeInTheDocument();
    fireEvent.mouseDown(within(section).getByRole('tab', { name: '7 days' }));
    expect(await within(section).findByRole('img', { name: /^Fan speed, last 7 days, sample data\. Now [\d,]+ RPM/ })).toBeInTheDocument();
  });

  it.each(['os-allocation-only', 'os-existing-system', 'os-releasing'])('show on %s too, which has a server', (name) => {
    open(name);
    expect(screen.getByTestId('fleet-plugin-reading-power')).toBeInTheDocument();
    expect(screen.getByTestId('fleet-plugin-reading-fan')).toBeInTheDocument();
    expect(screen.getByTestId('fleet-plugin-sample-data')).toBeInTheDocument();
  });

  // Power is set here as if Fleet still reported it, so each card has to leave it out.
  it.each(['build-runner', 'awaiting-delivery', 'os-taken-back', 'os-server-taken-back', 'custody-lost', 'custody-lost-releasing', 'rejected'])(
    'are hidden on %s, which has no server, and no card shows its power',
    (name) => {
      open(name, { powerObserved: 'On', powerIntent: 'Off' });
      expect(screen.queryByTestId('fleet-plugin-readings')).toBeNull();
      expect(document.body).not.toHaveTextContent(/power|sample data|fan speed/i);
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

  it('take the sample mark from the readings, so it goes only when none is a sample', () => {
    const points = [{ time: 0, value: 1 }, { time: 1, value: 2 }];
    const real = (key: 'power' | 'fan') => ({ key, unit: 'W' as const, sample: false as const, points: readings.measured(points) });
    const hook = vi.spyOn(readings, 'useMachineReadings');
    hook.mockReturnValue([{ key: 'power', unit: 'W', sample: true, points }, real('fan')]);
    const { unmount } = render(<Readings machine={machineOf('os-none')} />);
    expect(screen.getByTestId('fleet-plugin-sample-data')).toBeInTheDocument();
    unmount();
    hook.mockReturnValue([real('power'), real('fan')]);
    render(<Readings machine={machineOf('os-none')} />);
    expect(screen.queryByTestId('fleet-plugin-sample-data')).toBeNull();
  });

  it('scale to three round lines that hold every value', () => {
    for (const values of [[300, 490], [6_500, 9_800], [0, 0], [438, 438], [1, 2], [399, 401]]) {
      const [low, middle, high] = scaleOf(values);
      expect(low).toBeLessThanOrEqual(Math.min(...values));
      expect(high).toBeGreaterThanOrEqual(Math.max(...values));
      expect(low).toBeGreaterThanOrEqual(0);
      expect(high - middle).toBeCloseTo(middle - low);
      expect(high).toBeGreaterThan(low);
    }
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
    expect(within(history).getAllByRole('listitem')[0]).toHaveTextContent(/^Debian 12 installed/);
  });
});
