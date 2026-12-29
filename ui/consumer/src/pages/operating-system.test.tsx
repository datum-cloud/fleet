// The Operating system slot and install dialog on the machine's page, against
// a stubbed project control plane.

import MachineDetail from './machine-detail';
import MachineList from './machine-list';
import { FIXTURE_CLASSES, FIXTURE_MACHINES, FIXTURE_PROFILES } from '../lib/fixtures';
import { FIXTURE_IMAGES, FIXTURE_KEY, fixtureInstall, STATUS } from '../lib/install-fixtures';
import type { RawMachine } from '../types';
import type { Installation, MachineImage } from '../../../shared/installation-api';
import { INSTALL_FAILURE_WORDS, INSTALL_WORDS } from '../../../shared/wording';
import { toast } from '@datum-cloud/datum-ui/toast';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

vi.mock('@datum-cloud/datum-ui/toast', () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

// The install flow is tested with installs on, whatever the page ships with.
const installs = vi.hoisted(() => ({ offered: true }));
vi.mock('../install-switch', () => ({
  get INSTALLS_OFFERED() {
    return installs.offered;
  },
}));

const BASE = '/api/proxy/apis/resourcemanager.miloapis.com/v1alpha1/projects/p1/control-plane/apis/metal.datumapis.com/v1alpha1';
const INSTALLS = `${BASE}/namespaces/default/installations`;
const NOW = Date.parse('2026-12-21T12:00:00Z');
const ago = (minutes: number) => new Date(NOW - minutes * 60_000).toISOString();
const LOGIN = { user: 'debian', address: '203.0.113.7' };
const USER_ONLY = { user: LOGIN.user };
const SECRET = 'Operator text about device-example that no customer may read.';

const server = {
  machine: {} as RawMachine,
  installs: [] as Installation[],
  images: [] as MachineImage[],
  /** An answer for the installs or images read, in place of the list. */
  installsAnswer: undefined as (() => Response) | undefined,
  imagesAnswer: undefined as (() => Response) | undefined,
  write: () => Response.json({}),
  /** An answer for the read of the machine, in place of it. */
  machineAnswer: undefined as (() => Response | Promise<Response>) | undefined,
  writes: [] as { method: string; url: string; body: unknown }[],
  reads: 0,
  machineReads: 0,
};

function machine(status: Partial<NonNullable<RawMachine['status']>> = {}, metadata: Partial<RawMachine['metadata']> = {}): RawMachine {
  return {
    metadata: { name: 'm', namespace: 'default', uid: 'uid-m', creationTimestamp: ago(9_000), ...metadata },
    spec: FIXTURE_MACHINES[0].spec,
    status: { ...FIXTURE_MACHINES[0].status, power: { state: 'On' }, ...status },
  };
}
const running = (name: string) => machine({ currentInstallationRef: { name } });
const withReasons = (bound: string, ready = bound) =>
  machine({
    conditions: [
      { type: 'Accepted', status: 'True' },
      { type: 'Bound', status: bound ? 'False' : 'True', reason: bound || 'ExclusiveBinding' },
      { type: 'Ready', status: 'False', reason: ready },
    ],
  });
const install = (name: string, created: number, status: NonNullable<Installation['status']>, spec: Partial<Installation['spec']> = {}) =>
  fixtureInstall('m', name, ago(created), status, spec);
const replaces = (name: string) => ({ expectedPredecessor: { type: 'Installation' as const, name } });
const A = install('a', 200, STATUS.installed(ago(180), LOGIN));

beforeEach(() => {
  Object.assign(server, {
    machine: machine(), installs: [], images: FIXTURE_IMAGES, installsAnswer: undefined, imagesAnswer: undefined, machineAnswer: undefined,
    write: () => Response.json({}), writes: [], reads: 0, machineReads: 0,
  });
  vi.mocked(toast.success).mockClear();
  vi.mocked(toast.error).mockClear();
  vi.useFakeTimers({ now: NOW, toFake: ['Date'] });
  vi.stubGlobal('fetch', async (url: string, init: RequestInit = {}) => {
    if (init.method !== 'GET') {
      server.writes.push({ method: init.method ?? '', url, body: JSON.parse(init.body as string) });
      return server.write();
    }
    const path = url.replace(BASE, '').split('?')[0];
    if (path.endsWith('/installations')) {
      server.reads++;
      return server.installsAnswer?.() ?? Response.json({ items: server.installs });
    }
    if (path.endsWith('/machineimages')) return server.imagesAnswer?.() ?? Response.json({ items: server.images });
    if (path === '/machineclasses') return Response.json({ items: FIXTURE_CLASSES });
    if (path === '/machineprofiles') return Response.json({ items: FIXTURE_PROFILES });
    if (path.endsWith('/machines')) return Response.json({ items: [server.machine] });
    server.machineReads++;
    return server.machineAnswer?.() ?? Response.json(server.machine);
  });
});
afterEach(() => {
  installs.offered = true;
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

async function open(page: 'detail' | 'list' = 'detail') {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[`/project/p1/services/metal${page === 'detail' ? '/m' : ''}`]}>
        <Routes>
          <Route path="/project/:projectId/services/:serviceSlug" element={<MachineList />} />
          <Route path="/project/:projectId/services/:serviceSlug/:machineName" element={<MachineDetail />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>
  );
  return client;
}

/** The card once the installs and image names are read. */
async function card() {
  const client = await open();
  await waitFor(() => expect(client.isFetching()).toBe(0));
  return screen.getByTestId('fleet-plugin-os-card');
}
/** The page of a machine without a server, where the server card says so and the slot is gone. */
async function expectNoServer() {
  const client = await open();
  await waitFor(() => expect(client.isFetching()).toBe(0));
  expect(screen.getByTestId('fleet-plugin-machine-hold')).toHaveTextContent(/No server assigned|Your server is on its way/);
  expect(screen.queryByTestId('fleet-plugin-os-card')).toBeNull();
  expect(screen.queryByRole('button', { name: /install|try again/i })).toBeNull();
  expect(document.body).not.toHaveTextContent(/not installed|ssh /i);
  cleanup();
}
const buttons = (element: HTMLElement) =>
  within(element).queryAllByRole('button').map((b) => b.textContent).filter(Boolean);

/** Opens one of the header's menus and returns its item. */
async function menuItem(menu: 'power' | 'more', name: string | RegExp) {
  fireEvent.keyDown(await screen.findByTestId(`fleet-plugin-${menu}-menu`), { key: 'Enter' });
  return screen.findByRole('menuitem', { name });
}

async function openDialog(button = 'Install operating system') {
  fireEvent.click(within(await card()).getByRole('button', { name: button }));
  return screen.findByRole('dialog');
}
const field = (dialog: HTMLElement, name: RegExp) => within(dialog).getByRole('textbox', { name });
const type = (element: HTMLElement, value: string) => {
  fireEvent.focus(element);
  fireEvent.change(element, { target: { value } });
};
const submitButton = (dialog: HTMLElement) => within(dialog).getByRole('button', { name: 'Install' });
async function submit(dialog: HTMLElement) {
  type(field(dialog, /to confirm/), 'm');
  await waitFor(() => expect(submitButton(dialog)).toBeEnabled());
  fireEvent.click(submitButton(dialog));
}
const onlyImage = () => (server.images = FIXTURE_IMAGES.slice(0, 1));

describe('the Operating system slot', () => {
  it('asks for an operating system and offers Install', async () => {
    const os = await card();
    expect(os).toHaveTextContent(INSTALL_WORDS.start);
    expect(os).toHaveTextContent(INSTALL_WORDS.startNote);
    expect(buttons(os)).toEqual(['Install operating system']);
  });

  it('sits under the server, above the readings', async () => {
    const os = await card();
    const follows = (a: HTMLElement, b: HTMLElement) => !!(a.compareDocumentPosition(b) & Node.DOCUMENT_POSITION_FOLLOWING);
    expect(follows(screen.getByTestId('fleet-plugin-machine-server'), os)).toBe(true);
    expect(follows(os, screen.getByTestId('fleet-plugin-readings'))).toBe(true);
  });

  it('shows a waiting install with a short reason, the time so far and Cancel', async () => {
    server.installs = [install('a', 5, STATUS.waiting('AddressUnavailable', ago(5)))];
    const os = await card();
    expect(os).toHaveTextContent('Waiting');
    expect(os).toHaveTextContent('For a network address');
    expect(os).toHaveTextContent('5 min so far');
    expect(buttons(os)).toEqual(['Cancel']);
  });

  it('shows a queued server job as waiting, without Cancel', async () => {
    server.installs = [install('a', 5, STATUS.queued(ago(4)))];
    const os = await card();
    expect(os).toHaveAttribute('data-state', 'waiting');
    expect(os).toHaveTextContent('For earlier work on the server to end');
    expect(buttons(os)).toEqual([]);
  });

  it('shows a running install with its image and time, no button, and Power and Restart off', async () => {
    server.installs = [install('a', 30, STATUS.installing(ago(12)))];
    const os = await card();
    expect(os).toHaveTextContent('Installing Debian 12');
    expect(os).toHaveTextContent('12 min so far');
    expect(buttons(os)).toEqual([]);
    expect(await menuItem('power', 'Power off')).toHaveAttribute('aria-disabled', 'true');
    expect(screen.getByTestId('fleet-plugin-restart-button')).toHaveAttribute('aria-disabled', 'true');
    // A disabled item takes no focus, so the menu itself says why.
    expect(screen.getByRole('menu')).toHaveAccessibleDescription(INSTALL_WORDS.powerOff);
    fireEvent.click(screen.getByTestId('fleet-plugin-restart-button'));
    fireEvent.click(screen.getByTestId('fleet-plugin-power-button'));
    expect(screen.queryByRole('dialog')).toBeNull();
  });

  it('does not say that an admitted install has started, and still keeps Power and Restart off', async () => {
    server.installs = [install('a', 30, STATUS.admitted(ago(12)))];
    const os = await card();
    expect(os).toHaveTextContent('Install of Debian 12 accepted');
    expect(os).toHaveTextContent('12 min so far');
    expect(os).toHaveTextContent(INSTALL_WORDS.admittedNote);
    expect(document.body).not.toHaveTextContent('Installing');
    expect(screen.getByText(INSTALL_WORDS.admittedShort)).toBeInTheDocument();
    expect(buttons(os)).toEqual([]);
    // It may be running, and a power change would stop it.
    expect(await menuItem('power', 'Power off')).toHaveAttribute('aria-disabled', 'true');
    expect(screen.getByTestId('fleet-plugin-restart-button')).toHaveAttribute('aria-disabled', 'true');
  });

  it.each(['Power off', 'Restart'])('closes an open %s dialog when an install starts to run', async (action) => {
    const client = await open();
    fireEvent.click(await menuItem('power', action));
    await screen.findByRole('dialog');
    server.installs = [install('a', 1, STATUS.installing(ago(0)))];
    await act(() => client.refetchQueries());
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  });

  it.each(['Power off', 'Restart'])('closes an open %s dialog when the server is taken back, and forgets the typed name', async (action) => {
    const client = await open();
    fireEvent.click(await menuItem('power', action));
    fireEvent.change(within(await screen.findByRole('dialog')).getByRole('textbox'), { target: { value: 'm' } });
    const held = server.machine;
    server.machine = withReasons('RecoveredByStaff');
    await act(() => client.refetchQueries());
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    server.machine = held;
    await act(() => client.refetchQueries());
    fireEvent.click(await menuItem('power', action));
    expect(within(await screen.findByRole('dialog')).getByRole('textbox')).toHaveValue('');
  });

  it('leaves Power and Restart on otherwise', async () => {
    await card();
    expect(await menuItem('power', 'Power off')).not.toHaveAttribute('aria-disabled');
    expect(screen.getByTestId('fleet-plugin-restart-button')).not.toHaveAttribute('aria-disabled');
  });

  it('shows the installed image, its date and the ssh command to copy', async () => {
    const writeText = vi.fn(async () => {});
    vi.stubGlobal('navigator', Object.assign(Object.create(navigator), { clipboard: { writeText } }));
    server.machine = running('a');
    server.installs = [A];
    const os = await card();
    expect(os).toHaveTextContent('Debian 12');
    expect(os).toHaveTextContent(/Installed 21 December, \d\d:\d\d/);
    expect(within(os).getByText('ssh debian@203.0.113.7')).toBeInTheDocument();
    expect(os).toHaveTextContent('Address at first boot');
    expect(os).not.toHaveTextContent('ssh-keygen');
    expect(buttons(os)).toEqual(['Copy', 'Reinstall']);
    await act(async () => void fireEvent.click(within(os).getByRole('button', { name: 'Copy ssh debian@203.0.113.7' })));
    expect(writeText).toHaveBeenCalledWith('ssh debian@203.0.113.7');
  });

  it.each([undefined, { user: 'debian', address: 'evil.example.com' }])('says no login was reported for %o', async (login) => {
    server.machine = running('a');
    server.installs = [install('a', 200, STATUS.installed(ago(180), login))];
    const os = await card();
    expect(os).toHaveTextContent('No login reported');
    expect(os).not.toHaveTextContent('ssh');
    expect(os.outerHTML).not.toContain('evil');
    expect(buttons(os)).toEqual(['Reinstall']);
  });

  it.each([
    ['installed', 'a', () => [install('a', 200, STATUS.installed(ago(180), USER_ONLY))], 'Reinstall'],
    ['reinstalled', 'b', () => [A, install('b', 60, STATUS.installed(ago(40), { ...USER_ONLY, address: '' }), replaces('a'))], 'Reinstall'],
    [
      'left by a failed reinstall',
      'b',
      () => [
        A,
        install('b', 60, STATUS.installed(ago(40), USER_ONLY), replaces('a')),
        install('c', 30, STATUS.refused('ImageWithdrawn', ago(29)), replaces('b')),
      ],
      'Try again',
    ],
  ])('names the user and says the address is not known on a system %s', async (_, current, list, button) => {
    server.machine = running(current);
    server.installs = list();
    for (const offered of [true, false]) {
      installs.offered = offered;
      const os = await card();
      expect(os).toHaveTextContent("Log in as debian. The address isn't known. Contact support to get it.");
      expect(document.body).not.toHaveTextContent(/ssh|undefined|No login reported|203\.0\.113\.7/);
      expect(os.querySelector('[data-login]')).toBeNull();
      expect(buttons(os)).toEqual(offered ? [button] : []);
      expect(screen.getByTestId('fleet-plugin-machine-status')).toHaveTextContent('Running');
      cleanup();
    }
  });

  it('adds the ssh-keygen line after a reinstall', async () => {
    server.machine = running('b');
    server.installs = [A, install('b', 60, STATUS.installed(ago(40), LOGIN), replaces('a'))];
    const os = await card();
    expect(within(os).getByText('ssh debian@203.0.113.7')).toBeInTheDocument();
    expect(within(os).getByText('ssh-keygen -R 203.0.113.7')).toBeInTheDocument();
    expect(os).toHaveTextContent(INSTALL_WORDS.hostKeyNote);
    // Still needed when the next reinstall fails and leaves this system.
    cleanup();
    server.installs.push(install('c', 30, STATUS.refused('ImageWithdrawn', ago(29)), replaces('b')));
    const after = await card();
    expect(after).toHaveTextContent('Reinstall failed');
    expect(within(after).getByText('ssh-keygen -R 203.0.113.7')).toBeInTheDocument();
  });

  it('offers nothing until the machine names the install that just finished', async () => {
    server.installs = [A];
    const os = await card();
    expect(within(os).getByText('ssh debian@203.0.113.7')).toBeInTheDocument();
    expect(buttons(os)).toEqual(['Copy']);
  });

  it.each([
    ['may have been changed', STATUS.failed('StepFailed', ago(40)), 'The disk may have been changed.'],
    ["wasn't changed", STATUS.failed('DeviceUnplaced', ago(40), 'Unchanged'), "The disk wasn't changed."],
    ["wasn't changed by a bad key", STATUS.refused('SSHKeyInvalid', ago(40)), "The disk wasn't changed."],
    ["wasn't changed by a refusal", STATUS.refused('ImageWithdrawn', ago(40)), "The disk wasn't changed."],
  ])('shows a failed install whose disk %s', async (_, status, sentence) => {
    server.installs = [install('a', 60, status)];
    const os = await card();
    expect(os).toHaveTextContent('Install failed');
    expect(INSTALL_FAILURE_WORDS).toHaveProperty(status.conditions?.[1].reason ?? '');
    expect(os).toHaveTextContent(INSTALL_FAILURE_WORDS[status.conditions?.[1].reason ?? '']);
    expect(os).toHaveTextContent(sentence);
    expect(os).not.toHaveTextContent('previous system');
    expect(buttons(os)).toEqual(['Try again']);
  });

  // This reason's own words say that nothing was installed. The disk line neither repeats nor contradicts them.
  it('says once that nothing was installed where SSH login is not available', async () => {
    expect(INSTALL_FAILURE_WORDS.SSHLoginUnavailable).toBe("SSH login isn't available at this location yet. Nothing was installed.");
    const refused = install('b', 30, STATUS.refused('SSHLoginUnavailable', ago(29)));
    server.installs = [refused];
    const os = await card();
    expect(os).toHaveTextContent(INSTALL_FAILURE_WORDS.SSHLoginUnavailable);
    expect(os).not.toHaveTextContent(/disk/i);
    expect(buttons(os)).toEqual(['Try again']);

    cleanup();
    server.installs = [install('a', 60, STATUS.failed('StepFailed', ago(40))), refused];
    const after = await card();
    expect(after).toHaveTextContent(`Nothing was installed.${INSTALL_WORDS.diskChangedEarlier}`);
    expect(after).not.toHaveTextContent(INSTALL_WORDS.diskChanged);

    cleanup();
    server.machine = running('a');
    server.installs = [A, install('b', 30, STATUS.refused('SSHLoginUnavailable', ago(29)), replaces('a'))];
    expect(await card()).toHaveTextContent(`Nothing was installed.${INSTALL_WORDS.previousKept}`);

    // A run that may have written can't claim it.
    cleanup();
    server.installs = [A, install('b', 30, STATUS.failed('SSHLoginUnavailable', ago(20)), replaces('a'))];
    const touched = await card();
    expect(touched).not.toHaveTextContent('Nothing was installed');
    expect(touched).toHaveTextContent(INSTALL_WORDS.diskChanged);
  });

  it('keeps the old login after a failed reinstall that left the disk alone', async () => {
    server.machine = running('a');
    server.installs = [A, install('b', 60, STATUS.failed('DeviceUnplaced', ago(50), 'Unchanged'), replaces('a'))];
    const os = await card();
    expect(os).toHaveTextContent('Reinstall failed');
    expect(os).toHaveTextContent('The previous system is still installed.');
    expect(within(os).getByText('ssh debian@203.0.113.7')).toBeInTheDocument();
    expect(buttons(os)).toEqual(['Copy', 'Try again']);
  });

  it('says the previous system may be gone when an earlier attempt may have written', async () => {
    server.machine = running('a');
    server.installs = [
      A,
      install('b', 60, STATUS.failed('StepFailed', ago(50)), replaces('a')),
      install('c', 30, STATUS.refused('ImageWithdrawn', ago(29)), replaces('a')),
    ];
    const os = await card();
    expect(os).toHaveTextContent('Reinstall failed');
    expect(os).toHaveTextContent('The previous system may be gone.');
    expect(os).not.toHaveTextContent('ssh debian');
  });

  it('shows the second of two at once as a note, never as failed', async () => {
    server.machine = running('a');
    server.installs = [A, install('b', 200, STATUS.refused('OvertakenByInstall', ago(180)))];
    const os = await card();
    expect(os).toHaveTextContent('Debian 12');
    expect(screen.getByTestId('fleet-plugin-os-second')).toHaveTextContent("It didn't run");
    expect(os).not.toHaveTextContent('failed');
  });

  it('hides the button when the server was assigned without an install disk', async () => {
    server.machine = withReasons('', 'AllocationOnly');
    const os = await card();
    expect(os).toHaveTextContent("Operating system installs aren't set up for this server yet. Contact support.");
    expect(screen.getByTestId('fleet-plugin-machine-status')).toHaveTextContent('Assigned · on');
    expect(document.body).not.toHaveTextContent(/ready for an operating system|first boot/i);
    expect(buttons(os)).toEqual([]);
  });

  it.each([
    ['an installed system', () => [A]],
    ['a failed install', () => [install('a', 60, STATUS.failed('StepFailed', ago(40)))]],
    ['a waiting install', () => [install('a', 5, STATUS.waiting('AddressUnavailable', ago(5)))]],
    ['a running install', () => [install('a', 5, STATUS.installing(ago(5)))]],
  ])('keeps showing %s while the machine is being released, without a button', async (_, installs) => {
    server.machine = machine({ currentInstallationRef: { name: 'a' } }, { deletionTimestamp: ago(1) });
    server.installs = installs();
    const os = await card();
    expect(os).not.toHaveTextContent('Not installed');
    expect(buttons(os).filter((name) => name !== 'Copy')).toEqual([]);
  });

  it('offers no Install on an empty machine that is being released', async () => {
    server.machine = machine({}, { deletionTimestamp: ago(1) });
    const os = await card();
    expect(os).toHaveTextContent('Not installed');
    expect(buttons(os)).toEqual([]);
  });

  // A taken-back or rejected machine never gets a server, so a request would wait for ever.
  it.each([
    ['taken back', () => withReasons('ReclaimedByProvider')],
    ['rejected', () => machine({ conditions: [{ type: 'Accepted', status: 'False', reason: 'QuotaDenied' }] })],
  ])('offers nothing on a machine %s, with or without earlier installs', async (_, gone) => {
    server.machine = gone();
    for (const installs of [[], [A], [install('a', 60, STATUS.failed('StepFailed', ago(40)))]]) {
      server.installs = installs;
      await expectNoServer();
    }
  });

  it.each(['AwaitingDelivery', 'CustodyLost', 'ReclaimedByProvider', 'RecoveredByStaff'])('leaves it to the server card to say there is no server (%s), and offers nothing', async (reason) => {
    server.machine = withReasons(reason);
    for (const installs of [[], [A]]) {
      server.installs = installs;
      await expectNoServer();
    }
  });

  // Its record is gone, so it may have run.
  it('does not say that nothing was installed when an install on a server taken back may have run', async () => {
    server.machine = withReasons('RecoveredByStaff');
    server.installs = [A, install('b', 30, { ...STATUS.refused('ServerTakenBack', ago(29)), outcome: { result: 'NotConfirmed', diskEffect: 'MayHaveChanged', retry: { safety: 'Unsafe' }, next: 'NewMachine' } }, replaces('a'))];
    const os = await card();
    expect(os).toHaveTextContent(`${INSTALL_WORDS.takenBackUnrecorded} To install, use another machine.${INSTALL_WORDS.diskChanged}`);
    expect(os).not.toHaveTextContent(/nothing was installed|previous system|ssh /i);
    expect(buttons(os)).toEqual([]);
  });

  it.each(['Adopted', 'AdoptedUnobserved', 'AdoptedNetworkNotAttached'])('says existing system on a server that ran a workload before (%s), and never offers an install', async (reason) => {
    for (const [installs, current] of [
      [[], undefined],
      [[A], 'a'],
      [[install('a', 60, STATUS.failed('StepFailed', ago(40)))], undefined],
    ] as const) {
      server.machine = { ...withReasons('', reason) };
      if (current) server.machine.status = { ...server.machine.status, currentInstallationRef: { name: current } };
      server.installs = [...installs];
      const os = await card();
      if (installs.length === 0) expect(os).toHaveTextContent('Existing system');
      expect(os).not.toHaveTextContent('Not installed');
      expect(buttons(os).filter((name) => name !== 'Copy')).toEqual([]);
      cleanup();
    }
  });

  it('says the disk may have been changed when only a refused second is left, and offers Install', async () => {
    server.installs = [install('b', 60, { ...STATUS.refused('OvertakenByInstall', ago(50)), lastRunUID: 'uid-deleted' })];
    const os = await card();
    expect(os).toHaveTextContent('The disk may have been changed.');
    expect(os).not.toHaveTextContent('Not installed');
    expect(screen.getByTestId('fleet-plugin-os-second')).toBeInTheDocument();
    expect(buttons(os)).toEqual(['Install operating system']);
    cleanup();
    server.machine = withReasons('', 'Adopted');
    expect(buttons(await card())).toEqual([]);
  });

  it('says what an install waits for while the machine has no server', async () => {
    server.machine = withReasons('AwaitingDelivery');
    server.installs = [install('a', 5, { ...STATUS.waiting('Delayed', ago(5)), machineUID: undefined })];
    const os = await card();
    expect(os).toHaveTextContent('Waiting');
    expect(os).toHaveTextContent('Delayed, still trying');
    expect(buttons(os)).toEqual(['Cancel']);
  });

  it.each([403, 500])("says it couldn't load on a %i, never not installed, and offers no install", async (status) => {
    server.installsAnswer = () => Response.json({ message: SECRET }, { status });
    const os = await card();
    expect(os).toHaveTextContent("Couldn't load the operating system");
    expect(os).not.toHaveTextContent('Not installed');
    expect(buttons(os)).toEqual(['Retry']);
    expect(document.documentElement.outerHTML).not.toContain(SECRET);
  });

  it('drops what it showed once the installs may not be read any more', async () => {
    server.machine = running('a');
    server.installs = [A];
    const client = await open();
    await screen.findByText('ssh debian@203.0.113.7');
    server.installsAnswer = () => Response.json({}, { status: 403 });
    await act(() => client.refetchQueries());
    const os = screen.getByTestId('fleet-plugin-os-card');
    await waitFor(() => expect(os).toHaveTextContent("Couldn't load the operating system"));
    expect(os).not.toHaveTextContent('ssh');
  });

  it('offers nothing on a state that could not be refreshed', async () => {
    const client = await open();
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-os-card')).toHaveTextContent(INSTALL_WORDS.start));
    server.installsAnswer = () => Response.json({}, { status: 500 });
    await act(() => client.refetchQueries());
    const os = screen.getByTestId('fleet-plugin-os-card');
    await waitFor(() => expect(os).toHaveTextContent("Couldn't refresh the operating system"));
    expect(buttons(os)).toEqual(['Retry']);
    // Nor does the page still call for an install it does not offer.
    expect(document.body).not.toHaveTextContent(INSTALL_WORDS.start);
    expect(screen.getByTestId('fleet-plugin-machine-status')).toHaveTextContent('Assigned · on');
    expect(screen.getByTestId('fleet-plugin-machine-status')).not.toHaveTextContent('operating system');
  });

  it.each([
    ['power', 'Power off', 'Escape'],
    ['power', 'Restart', 'Cancel'],
    ['more', /^Release/, 'Cancel'],
    ['more', /^Release/, 'Escape'],
  ] as const)('gives the focus back to the %s menu after %s is closed with %s', async (menu, item, how) => {
    await card();
    fireEvent.click(await menuItem(menu, item));
    const dialog = await screen.findByRole('dialog');
    if (how === 'Escape') fireEvent.keyDown(dialog, { key: 'Escape' });
    else fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    await waitFor(() => expect(screen.getByTestId(`fleet-plugin-${menu}-menu`)).toHaveFocus());
  });

  it("never shows Fleet's messages or names", async () => {
    server.machine = running('a');
    for (const last of [
      install('b', 5, STATUS.waiting('SomeNewReason', ago(5))),
      install('b', 5, STATUS.installing(ago(5))),
      install('b', 5, STATUS.failed('SomeNewReason', ago(4))),
      install('b', 5, STATUS.refused('OvertakenByInstall', ago(4))),
    ]) {
      server.installs = [A, last];
      await card();
      const html = document.documentElement.outerHTML;
      expect(last.status?.conditions?.[0].message).toBe(SECRET);
      expect(html).not.toContain(SECRET);
      expect(html).not.toContain('SomeNewReason');
      expect(document.body.textContent).not.toContain('Installation');
      cleanup();
    }
  });
});

describe('while no installs are offered', () => {
  beforeEach(() => (installs.offered = false));

  it.each([
    ['an empty machine', () => machine()],
    ['a server Fleet does not install on', () => withReasons('', 'AllocationOnly')],
  ])('says so in one line on %s, with no button', async (_, target) => {
    server.machine = target();
    const os = await card();
    expect(os.textContent).toBe(`${INSTALL_WORDS.title}${INSTALL_WORDS.off}`);
    expect(buttons(os)).toEqual([]);
    expect(screen.getByTestId('fleet-plugin-machine-status')).toHaveTextContent('Assigned · on');
    expect(screen.queryByText('Address set at first boot')).toBeNull();
  });

  it('still shows an installed system and its login, without Reinstall', async () => {
    server.machine = running('a');
    server.installs = [A];
    const os = await card();
    expect(os).toHaveTextContent('Debian 12');
    expect(os).toHaveTextContent('ssh debian@203.0.113.7');
    expect(buttons(os)).toEqual(['Copy']);
  });

  it.each([
    ['SSHKeyInvalid', "One of the SSH keys couldn't be used."],
    ['ImageWithdrawn', "This image isn't available to the project any more."],
  ])('still says why an install failed (%s), without telling anyone to install again', async (reason, words) => {
    const failed = install('b', 30, STATUS.refused(reason, ago(29)));
    server.installs = [failed];
    const os = await card();
    expect(os.textContent).toBe(`Install failed${words}${INSTALL_WORDS.diskUnchanged}`);
    expect(buttons(os)).toEqual([]);

    cleanup();
    installs.offered = true;
    server.installs = [failed];
    expect(await card()).toHaveTextContent(/Try again with another key\.|Choose another image\./);
  });

  it('still lets a waiting install be cancelled', async () => {
    server.installs = [install('a', 5, STATUS.waiting('AddressUnavailable', ago(5)))];
    expect(buttons(await card())).toEqual(['Cancel']);
  });

  it('offers nothing after a disk may have changed', async () => {
    server.installs = [install('b', 30, { ...STATUS.refused('OvertakenByInstall', ago(29)), lastRunUID: 'uid-deleted' })];
    const os = await card();
    expect(os).toHaveTextContent(INSTALL_WORDS.diskChanged);
    expect(buttons(os)).toEqual([]);
  });
});

describe('cancelling', () => {
  it('deletes exactly the version the card shows', async () => {
    server.installs = [install('a', 5, STATUS.waiting('AddressUnavailable', ago(5)))];
    fireEvent.click(within(await card()).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith(INSTALL_WORDS.cancel.done));
    expect(server.writes).toEqual([
      {
        method: 'DELETE',
        url: `${INSTALLS}/a`,
        body: { apiVersion: 'v1', kind: 'DeleteOptions', preconditions: { uid: 'uid-a', resourceVersion: '1' } },
      },
    ]);
  });

  it('says it already started or changed on a conflict, and reads again', async () => {
    server.installs = [install('a', 5, STATUS.waiting('AddressUnavailable', ago(5)))];
    server.write = () => {
      server.installs = [install('a', 5, STATUS.installing(ago(0)))];
      return Response.json({ message: SECRET }, { status: 409 });
    };
    const os = await card();
    fireEvent.click(within(os).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith(INSTALL_WORDS.cancel.changed));
    await waitFor(() => expect(os).toHaveTextContent('Installing Debian 12'));
  });
});

describe('a cancel that fails', () => {
  it.each([
    [404, 'success', INSTALL_WORDS.cancel.done],
    [403, 'error', INSTALL_WORDS.cancel.forbidden],
    [500, 'error', INSTALL_WORDS.cancel.failed],
  ] as const)('on a %i says so in its own words', async (status, kind, words) => {
    server.installs = [install('a', 5, STATUS.waiting('AddressUnavailable', ago(5)))];
    server.write = () => Response.json({ message: SECRET }, { status });
    fireEvent.click(within(await card()).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(toast[kind]).toHaveBeenCalledWith(words));
    expect(toast[kind === 'error' ? 'success' : 'error']).not.toHaveBeenCalled();
  });
});

describe('the install dialog', () => {
  it('asks for an image, keys and the name only, and names the disk without a choice', async () => {
    const dialog = await openDialog();
    expect(within(dialog).getAllByRole('combobox')).toHaveLength(1);
    expect(within(dialog).getAllByRole('textbox')).toEqual([field(dialog, /SSH public keys/), field(dialog, /to confirm/)]);
    expect(dialog).toHaveTextContent("This server's install disk");
  });

  it('posts exactly the request, strictly, once the name is typed', async () => {
    onlyImage();
    const dialog = await openDialog();
    expect(dialog).toHaveTextContent('Everything on this disk is erased.');
    expect(submitButton(dialog)).toBeDisabled();
    type(field(dialog, /SSH public keys/), `${FIXTURE_KEY}\n`);
    type(field(dialog, /to confirm/), 'M');
    expect(submitButton(dialog)).toBeDisabled();
    await submit(dialog);
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(server.writes).toEqual([
      {
        method: 'POST',
        url: `${INSTALLS}?fieldValidation=Strict`,
        body: {
          apiVersion: 'metal.datumapis.com/v1alpha1',
          kind: 'Installation',
          metadata: { generateName: 'm-', namespace: 'default' },
          spec: {
            machineRef: { name: 'm' },
            imageRef: { name: 'debian-12' },
            bootstrapConfigRef: { name: 'ssh-authorized-keys' },
            sshAuthorizedKeys: [FIXTURE_KEY],
            expectedPredecessor: { type: 'None' },
          },
        },
      },
    ]);
    expect(toast.success).toHaveBeenCalledWith('Requested Debian 12 on m');
  });

  it.each([
    ['no images', []],
    ['only images that are withdrawn or take no keys', FIXTURE_IMAGES.slice(2)],
  ])('says so and keeps Install off with %s', async (_, images) => {
    server.images = images;
    const dialog = await openDialog();
    expect(within(dialog).getByText('No images are available to this project yet')).toBeInTheDocument();
    type(field(dialog, /to confirm/), 'm');
    await act(async () => {});
    expect(submitButton(dialog)).toBeDisabled();
  });

  it("says images couldn't be loaded, which is not the same as none", async () => {
    server.imagesAnswer = () => Response.json({ message: SECRET }, { status: 500 });
    const dialog = await openDialog();
    expect(dialog).toHaveTextContent("Couldn't load images");
    expect(dialog).not.toHaveTextContent('No images');
    expect(submitButton(dialog)).toBeDisabled();
  });

  it.each([
    ['Reinstall', () => ((server.machine = running('a')), [A]), { type: 'Installation', name: 'a' }],
    ['Try again', () => [install('a', 60, STATUS.failed('StepFailed', ago(40)))], { type: 'None' }],
  ])('%s starts from the last image and keys, and names what it replaces', async (button, installs, predecessor) => {
    server.installs = installs();
    const dialog = await openDialog(button);
    expect(within(dialog).getByRole('combobox')).toHaveTextContent('Debian 12');
    expect(field(dialog, /SSH public keys/)).toHaveValue(FIXTURE_KEY);
    expect(field(dialog, /to confirm/)).toHaveValue('');
    await submit(dialog);
    await waitFor(() => expect(server.writes).toHaveLength(1));
    expect(server.writes[0].body).toMatchObject({ spec: { imageRef: { name: 'debian-12' }, expectedPredecessor: predecessor } });
  });

  it('tries a failed reinstall again as a new install, with its own image and keys, replacing the installed one', async () => {
    const other = `${FIXTURE_KEY}-2`;
    server.machine = running('a');
    server.installs = [
      A,
      install('b', 60, STATUS.failed('StepFailed', ago(40)), { ...replaces('a'), imageRef: { name: 'ubuntu-24-04' }, sshAuthorizedKeys: [other] }),
    ];
    const dialog = await openDialog('Try again');
    expect(within(dialog).getByRole('combobox')).toHaveTextContent('Ubuntu 24.04');
    expect(field(dialog, /SSH public keys/)).toHaveValue(other);
    await submit(dialog);
    await waitFor(() => expect(server.writes).toHaveLength(1));
    expect(server.writes[0]).toMatchObject({
      method: 'POST',
      url: `${INSTALLS}?fieldValidation=Strict`,
      body: {
        metadata: { generateName: 'm-' },
        spec: { imageRef: { name: 'ubuntu-24-04' }, sshAuthorizedKeys: [other], expectedPredecessor: { type: 'Installation', name: 'a' } },
      },
    });
  });

  it('does not fill in an image that is no longer offered', async () => {
    server.machine = running('a');
    server.installs = [install('a', 200, STATUS.installed(ago(180), LOGIN), { imageRef: { name: 'debian-11' } })];
    const dialog = await openDialog('Reinstall');
    expect(within(dialog).getByRole('combobox')).toHaveTextContent('Choose an image');
    await submit(dialog);
    expect((await within(dialog).findAllByText('Choose an image')).length).toBeGreaterThan(1);
    expect(server.writes).toEqual([]);
  });

  // A value read at submit would name the install that finished meanwhile, and Fleet would erase it.
  it('replaces what was installed when the dialog opened, not at submit', async () => {
    onlyImage();
    const client = await open();
    fireEvent.click(await screen.findByRole('button', { name: 'Install operating system' }));
    const dialog = await screen.findByRole('dialog');
    await within(dialog).findByRole('combobox');
    server.machine = running('a');
    server.installs = [A];
    await act(() => client.refetchQueries());
    await waitFor(() => expect(screen.getByTestId('fleet-plugin-os-card')).toHaveAttribute('data-state', 'installed'));
    type(field(dialog, /SSH public keys/), FIXTURE_KEY);
    await submit(dialog);
    await waitFor(() => expect(server.writes).toHaveLength(1));
    expect(server.writes[0].body).toMatchObject({ spec: { expectedPredecessor: { type: 'None' } } });
  });

  it('closes when another machine has taken the name', async () => {
    const client = await open();
    fireEvent.click(await screen.findByRole('button', { name: 'Install operating system' }));
    await screen.findByRole('dialog');
    server.machine = machine({}, { uid: 'uid-new' });
    await act(() => client.refetchQueries());
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  });

  describe('checks the machine once more before it asks', () => {
    async function filled() {
      onlyImage();
      const dialog = await openDialog();
      type(field(dialog, /SSH public keys/), FIXTURE_KEY);
      return dialog;
    }

    it('requests nothing on a machine recreated under the same name while the dialog was open', async () => {
      const dialog = await filled();
      server.machine = machine({}, { uid: 'uid-new' });
      // The page has not read the new machine, so the dialog is still open.
      await submit(dialog);
      await waitFor(() => expect(toast.error).toHaveBeenCalledWith('m was released, and a new machine has its name. Nothing was requested.'));
      await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
      expect(server.writes).toEqual([]);
      expect(toast.success).not.toHaveBeenCalled();
    });

    it.each([
      // Fleet refuses such an install.
      ['is being released', () => machine({}, { deletionTimestamp: ago(0) })],
      ['lost its server', () => withReasons('CustodyLost')],
      ['runs an existing system', () => withReasons('', 'AdoptedUnobserved')],
    ])('requests nothing on a machine that %s by then', async (_, changed) => {
      const dialog = await filled();
      server.machine = changed();
      await submit(dialog);
      await waitFor(() => expect(toast.error).toHaveBeenCalledWith("m has changed, so an operating system can't be installed on it. Nothing was requested."));
      await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
      expect(server.writes).toEqual([]);
      expect(toast.success).not.toHaveBeenCalled();
    });

    it.each([
      ['fails', () => Response.json({ message: SECRET }, { status: 500 })],
      ['gets no answer', () => { throw new TypeError(SECRET); }],
      ['gives no UID', () => Response.json(machine({}, { uid: undefined }))],
    ])('requests nothing when that read %s', async (_, answer) => {
      const dialog = await filled();
      server.machineAnswer = answer;
      await submit(dialog);
      await waitFor(() => expect(document.body).toHaveTextContent(INSTALL_WORDS.errors.unchecked));
      expect(server.writes).toEqual([]);
      expect(document.documentElement.outerHTML).not.toContain(SECRET);
    });

    it('requests it after a read that failed once', async () => {
      const dialog = await filled();
      server.machineAnswer = () => Response.json({}, { status: 503 });
      await submit(dialog);
      expect(await screen.findByTestId('fleet-plugin-install-error')).toHaveTextContent(INSTALL_WORDS.errors.unchecked);
      server.machineAnswer = undefined;
      await waitFor(() => expect(submitButton(dialog)).toBeEnabled());
      fireEvent.click(submitButton(dialog));
      await waitFor(() => expect(server.writes).toHaveLength(1));
    });

    it('requests nothing when the dialog is closed during that read', async () => {
      const dialog = await filled();
      let answer = (_: Response) => {};
      server.machineAnswer = () => new Promise<Response>((resolve) => (answer = resolve));
      const reads = server.machineReads;
      await submit(dialog);
      await waitFor(() => expect(server.machineReads).toBe(reads + 1));
      fireEvent.keyDown(dialog, { key: 'Escape' });
      await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
      await act(async () => answer(Response.json(server.machine)));
      await act(() => new Promise((resolve) => setTimeout(resolve, 20)));
      expect(server.writes).toEqual([]);
    });
  });

  it.each([
    ['is found to run an existing system', () => withReasons('', 'AdoptedUnobserved')],
    ['loses its server', () => withReasons('CustodyLost')],
  ])('closes when the machine %s', async (_, changed) => {
    const client = await open();
    fireEvent.click(await screen.findByRole('button', { name: 'Install operating system' }));
    await screen.findByRole('dialog');
    server.machine = changed();
    await act(() => client.refetchQueries());
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  });

  it('closes when the machine starts to be released', async () => {
    const client = await open();
    fireEvent.click(await screen.findByRole('button', { name: 'Install operating system' }));
    await screen.findByRole('dialog');
    server.machine = machine({}, { deletionTimestamp: ago(0) });
    await act(() => client.refetchQueries());
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  });

  describe('when a private key is pasted', () => {
    const MARK = 'RkFLRS1TRUNSRVQtN2YzYQ';
    const PEM = `-----BEGIN OPENSSH PRIVATE KEY-----\n${MARK}\n-----END OPENSSH PRIVATE KEY-----`;
    const METHODS = ['log', 'info', 'warn', 'error', 'debug'] as const;
    /** What the field held when an input event reached the document, where the form library reads it. */
    let seen: string[] = [];
    const see = (event: Event) => seen.push((event.target as HTMLTextAreaElement).value);
    beforeEach(() => {
      seen = [];
      document.addEventListener('input', see);
      for (const method of METHODS) vi.spyOn(console, method);
    });
    afterEach(() => {
      document.removeEventListener('input', see);
      vi.restoreAllMocks();
    });
    // A browser sends an input event for typing, paste and drop.
    const enter = (dialog: HTMLElement, value: string) => {
      fireEvent.focus(keysOf(dialog));
      fireEvent.input(keysOf(dialog), { target: { value } });
    };
    const keysOf = (dialog: HTMLElement) => field(dialog, /SSH public keys/) as HTMLTextAreaElement;
    const expectGone = () => {
      expect(document.body.outerHTML).not.toContain(MARK);
      for (const { value, defaultValue } of document.querySelectorAll('textarea')) expect(value + defaultValue).not.toContain(MARK);
      expect(seen.join()).not.toContain(MARK);
      expect(JSON.stringify(server.writes)).not.toContain(MARK);
      for (const method of METHODS) expect(JSON.stringify(vi.mocked(console[method]).mock.calls)).not.toContain(MARK);
    };

    it('clears it at once, says so, and never sends, logs or brings it back', async () => {
      onlyImage();
      const dialog = await openDialog();
      enter(dialog, PEM);
      expect(keysOf(dialog)).toHaveValue('');
      expect(seen).toEqual(['']);
      expect(within(dialog).getByText(INSTALL_WORDS.keys.private)).toBeInTheDocument();
      expectGone();

      fireEvent.blur(keysOf(dialog));
      await submit(dialog);
      await act(() => new Promise((resolve) => setTimeout(resolve, 20)));
      expect(within(dialog).getByText(INSTALL_WORDS.keys.private)).toBeInTheDocument();
      expect(within(dialog).queryByText(INSTALL_WORDS.keys.none)).toBeNull();
      expect(server.writes).toEqual([]);
      expectGone();

      fireEvent.keyDown(dialog, { key: 'Escape' });
      await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
      fireEvent.click(screen.getByRole('button', { name: 'Install operating system' }));
      const again = await screen.findByRole('dialog');
      expect(keysOf(again)).toHaveValue('');
      expect(within(again).queryByText(INSTALL_WORDS.keys.private)).toBeNull();
      expectGone();
    });

    it('drops the message once a good key is entered, and sends only that key', async () => {
      onlyImage();
      const dialog = await openDialog();
      enter(dialog, PEM);
      enter(dialog, FIXTURE_KEY);
      expect(within(dialog).queryByText(INSTALL_WORDS.keys.private)).toBeNull();
      await submit(dialog);
      await waitFor(() => expect(server.writes).toHaveLength(1));
      expect(server.writes[0].body).toMatchObject({ spec: { sshAuthorizedKeys: [FIXTURE_KEY] } });
      expectGone();
    });

    it('keeps the public keys around it, but not one on the same line', async () => {
      onlyImage();
      const dialog = await openDialog();
      enter(dialog, FIXTURE_KEY);
      enter(dialog, `${FIXTURE_KEY}\n${PEM}\n${FIXTURE_KEY} ${PEM.replaceAll('\n', ' ')}`);
      expect(keysOf(dialog)).toHaveValue(FIXTURE_KEY);
      expect(within(dialog).getByText(INSTALL_WORDS.keys.private)).toBeInTheDocument();
      expectGone();
    });

    it('still says what is wrong with the public keys that stay', async () => {
      onlyImage();
      const dialog = await openDialog();
      const six = [...'ABCDEF'].map((letter) => FIXTURE_KEY.replace(/A{42}(?= )/, letter.repeat(42)));
      expect(new Set(six).size).toBe(6);
      enter(dialog, [...six, PEM].join('\n'));
      await submit(dialog);
      expect(await within(dialog).findByText(INSTALL_WORDS.keys.tooMany)).toBeInTheDocument();
      expect(within(dialog).getByText(INSTALL_WORDS.keys.private)).toBeInTheDocument();
      expect(server.writes).toEqual([]);
      expectGone();
    });

    it('clears it again when it comes back, and from a change event alone', async () => {
      const dialog = await openDialog();
      for (let i = 0; i < 2; i++) {
        enter(dialog, PEM);
        expect(keysOf(dialog)).toHaveValue('');
      }
      type(keysOf(dialog), PEM);
      expect(keysOf(dialog)).toHaveValue('');
      expectGone();
    });
  });

  it('never fills in a private key stored with an earlier install', async () => {
    server.installs = [install('a', 60, STATUS.failed('StepFailed', ago(40)), { sshAuthorizedKeys: ['-----BEGIN RSA PRIVATE KEY----- ZmFrZQ', FIXTURE_KEY] })];
    const dialog = await openDialog('Try again');
    expect(field(dialog, /SSH public keys/)).toHaveValue(FIXTURE_KEY);
    expect(document.body.outerHTML).not.toContain('ZmFrZQ');
  });

  it("keeps nothing of the API's text where the host portal could log it", async () => {
    onlyImage();
    server.write = () =>
      Response.json({ message: `Installation.metal.datumapis.com "m-abcde" is invalid: spec.sshAuthorizedKeys[0]: Invalid value: "${SECRET}": no` }, { status: 422 });
    const client = await open();
    fireEvent.click(await screen.findByRole('button', { name: 'Install operating system' }));
    const dialog = await screen.findByRole('dialog');
    await within(dialog).findByRole('combobox');
    type(field(dialog, /SSH public keys/), FIXTURE_KEY);
    await submit(dialog);
    expect(await screen.findByTestId('fleet-plugin-install-error')).toHaveTextContent(INSTALL_WORDS.errors.refused);
    expect(document.body.outerHTML).not.toContain(SECRET);
    const errors = client.getMutationCache().getAll().map(({ state }) => state.error);
    expect(errors).toHaveLength(1);
    expect(`${errors[0]?.message} ${errors[0]?.stack}`).not.toContain(SECRET);
  });

  it.each([
    ['an API that does not know the key field', () => Response.json({ message: `strict decoding error: unknown field "spec.sshAuthorizedKeys" ${SECRET}` }, { status: 400 }), INSTALL_WORDS.errors.keysUnsupported],
    ['another refusal', () => Response.json({ message: SECRET }, { status: 422 }), INSTALL_WORDS.errors.refused],
    ['no permission', () => Response.json({ message: SECRET }, { status: 403 }), INSTALL_WORDS.errors.forbidden],
    ['a gateway error, whose outcome is unknown', () => Response.json({ message: SECRET }, { status: 502 }), INSTALL_WORDS.errors.unconfirmed],
    ['no answer', () => { throw new TypeError(SECRET); }, INSTALL_WORDS.errors.unconfirmed],
  ])('stays open and explains %s in its own words', async (_, answer, words) => {
    onlyImage();
    server.write = answer;
    const dialog = await openDialog();
    type(field(dialog, /SSH public keys/), FIXTURE_KEY);
    await submit(dialog);
    expect(await screen.findByTestId('fleet-plugin-install-error')).toHaveTextContent(words);
    expect(screen.getByRole('dialog')).toBeInTheDocument();
    expect(document.documentElement.outerHTML).not.toContain(SECRET);
    expect(document.body.textContent).not.toContain('unknown field');
  });
});

describe('releasing during an install', () => {
  const NOTE = INSTALL_WORDS.releaseNote;

  it.each([
    ['running', STATUS.installing(ago(5)), true],
    ['queued', STATUS.queued(ago(5)), true],
    ['waiting without a job', STATUS.waiting('AddressUnavailable', ago(5)), false],
    ['finished', STATUS.installed(ago(5), LOGIN), false],
  ])('stays offered, and says the release waits only when one is %s', async (_, status, shown) => {
    server.installs = [install('a', 10, status)];
    await card();
    fireEvent.click(await menuItem('more', 'Release'));
    const dialog = await screen.findByRole('dialog');
    if (shown) expect(dialog).toHaveTextContent(NOTE);
    else expect(dialog).not.toHaveTextContent(NOTE);
  });

  it('says so from the machines list too', async () => {
    server.installs = [install('a', 10, STATUS.installing(ago(5)))];
    await open('list');
    fireEvent.click(await screen.findByRole('button', { name: 'Release m' }));
    await waitFor(() => expect(screen.getByRole('dialog')).toHaveTextContent(NOTE));
  });
});

describe('polling', () => {
  it.each([
    ['fast while an install waits', () => [install('a', 5, STATUS.waiting('AddressUnavailable', ago(5)))], 3_000],
    ['fast while one runs', () => [install('a', 5, STATUS.installing(ago(5)))], 3_000],
    ['normally otherwise', () => [], 10_000],
    ["normally while only another machine's runs", () => [fixtureInstall('n', 'x', ago(5), STATUS.installing(ago(5)))], 10_000],
  ])('reads the installs and the machine again %s', async (_, installs, interval) => {
    vi.useFakeTimers({ now: NOW });
    server.installs = installs();
    await open();
    await act(() => vi.advanceTimersByTimeAsync(5));
    const once = server.reads;
    const machineOnce = server.machineReads;
    await act(() => vi.advanceTimersByTimeAsync(interval - 100));
    expect(server.reads).toBe(once);
    expect(server.machineReads).toBe(machineOnce);
    await act(() => vi.advanceTimersByTimeAsync(200));
    expect(server.reads).toBe(once + 1);
    expect(server.machineReads).toBe(machineOnce + 1);
  });
});
