// The Operating system slot and install dialog on the machine's page, against
// a stubbed project control plane.

import MachineDetail from './machine-detail';
import MachineList from './machine-list';
import { FIXTURE_CLASSES, FIXTURE_MACHINES, FIXTURE_PROFILES } from '../lib/fixtures';
import { CAUSES, FIXTURE_IMAGES, FIXTURE_KEY, fixtureInstall, fixtureOperatingSystem, STATUS, WAITING_MESSAGES } from '../lib/install-fixtures';
import type { RawMachine } from '../types';
import type { Installation, MachineImage } from '../../../shared/installation-api';
import { CAUSE_SIDE_WORDS, DISK_EFFECT_WORDS, INSTALL_RESULT_WORDS, INSTALL_WORDS, MACHINE_PAGE_WORDS as PAGE } from '../../../shared/wording';
import { toast } from '@datum-cloud/datum-ui/toast';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

vi.mock('@datum-cloud/datum-ui/toast', () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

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
  /** An answer for the read of one Installation by name; the installs' own by default. */
  installAnswer: undefined as ((name: string) => Response) | undefined,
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
    status: {
      ...FIXTURE_MACHINES[0].status,
      power: { state: 'On', observedAt: ago(1) },
      storage: { drives: [{ name: 'disk-0', sizeBytes: 960e9, type: 'NVMe', boot: true }, { name: 'disk-1', sizeBytes: 3.84e12, type: 'NVMe' }] },
      ...status,
    },
  };
}
/** The machine as Fleet serves it, with the OS status its projector writes from the installs. */
const projected = (): RawMachine =>
  server.machine.status && !server.machine.status.operatingSystem
    ? { ...server.machine, status: { ...server.machine.status, operatingSystem: fixtureOperatingSystem(server.machine, server.installs) } }
    : server.machine;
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
    machine: machine(), installs: [], images: FIXTURE_IMAGES, installAnswer: undefined, installsAnswer: undefined, imagesAnswer: undefined, machineAnswer: undefined,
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
    const one = /\/installations\/([^/]+)$/.exec(path)?.[1];
    if (one) {
      if (server.installAnswer) return server.installAnswer(one);
      const found = server.installs.find(({ metadata }) => metadata.name === one);
      return found ? Response.json(found) : Response.json({ reason: 'NotFound' }, { status: 404 });
    }
    if (path.endsWith('/machineimages')) return server.imagesAnswer?.() ?? Response.json({ items: server.images });
    if (path === '/machineclasses') return Response.json({ items: FIXTURE_CLASSES });
    if (path === '/machineprofiles') return Response.json({ items: FIXTURE_PROFILES });
    if (path.endsWith('/machines')) return Response.json({ items: [projected()] });
    server.machineReads++;
    return server.machineAnswer?.() ?? Response.json(projected());
  });
});
afterEach(() => {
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
const submitButton = (dialog: HTMLElement) => within(dialog).getByTestId('fleet-plugin-install-submit');
async function submit(dialog: HTMLElement) {
  await waitFor(() => expect(submitButton(dialog)).toBeEnabled());
  fireEvent.click(submitButton(dialog));
}
/** The creates the API stored, without the dry runs before them. */
const creates = () => server.writes.filter(({ method, url }) => method === 'POST' && !url.includes('dryRun='));
const NAME = expect.stringMatching(/^m-[bcdfghjklmnpqrstvwxz2456789]{5}$/);
const onlyImage = () => (server.images = FIXTURE_IMAGES.slice(0, 1));

// How Fleet ends an install, with the customer's cause.
const notStarted = (time: string) => STATUS.failed(time, 2, { cause: CAUSES.installerNotStarted });
const mayHaveChanged = (time: string) =>
  STATUS.failed(time, 3, { result: 'Interrupted', cause: CAUSES.interrupted, diskEffect: 'MayHaveChanged', retry: { safety: 'Unsafe' }, next: 'Reinstall' });
const imageGone = (time: string) => STATUS.refused(time, CAUSES.imageUnavailable, { safety: 'AfterFix' }, 'ChooseImage');
const status = (os: HTMLElement) => within(os).getByTestId('fleet-os-status');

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

  // Cancel waits for Fleet to cancel at a safe boundary (#1090): a delete stops nothing once the site has the install.
  it("shows a waiting install with the API's sentence and the time so far, and no Cancel", async () => {
    server.installs = [install('a', 5, STATUS.waiting('AddressUnavailable', ago(5)))];
    const os = await card();
    expect(status(os)).toHaveAttribute('data-state', 'Waiting');
    expect(os).toHaveTextContent(WAITING_MESSAGES.AddressUnavailable);
    expect(os).toHaveTextContent('5m 00s so far');
    expect(buttons(os)).toEqual([]);
  });

  // Fleet admitted it, so the OS status says Installing, but no step has started.
  it("says why an admitted install hasn't started, in the API's sentence, without Cancel and with Power off", async () => {
    server.installs = [install('a', 5, STATUS.queued(ago(4)))];
    const os = await card();
    expect(status(os)).toHaveAttribute('data-state', 'Installing');
    expect(os).toHaveTextContent(WAITING_MESSAGES.ServerBusy);
    // The five steps, none started yet.
    expect(within(os).getAllByTestId('fleet-step').map((step) => step.getAttribute('data-state'))).toEqual(Array(5).fill('Pending'));
    expect(buttons(os)).toEqual([]);
    expect(await menuItem('power', 'Power off')).toHaveAttribute('aria-disabled', 'true');
  });

  it('shows a running install with its image and steps, no button, and Power and Restart off', async () => {
    server.installs = [install('a', 30, STATUS.installing(ago(12)))];
    const os = await card();
    expect(status(os)).toHaveTextContent('Debian 12 · Installing');
    expect(within(os).getByRole('list')).toBeInTheDocument();
    expect(buttons(os)).toEqual([]);
    expect(await menuItem('power', 'Power off')).toHaveAttribute('aria-disabled', 'true');
    expect(screen.getByTestId('fleet-plugin-restart-button')).toHaveAttribute('aria-disabled', 'true');
    // A disabled item takes no focus, so the menu itself says why.
    expect(screen.getByRole('menu')).toHaveAccessibleDescription(INSTALL_WORDS.powerOff);
    fireEvent.click(screen.getByTestId('fleet-plugin-restart-button'));
    fireEvent.click(screen.getByTestId('fleet-plugin-power-button'));
    expect(screen.queryByRole('dialog')).toBeNull();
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

  it('shows the installed image, its build, when, and the ssh command to copy', async () => {
    const writeText = vi.fn(async () => {});
    vi.stubGlobal('navigator', Object.assign(Object.create(navigator), { clipboard: { writeText } }));
    server.machine = running('a');
    server.installs = [A];
    const os = await card();
    expect(status(os)).toHaveTextContent(/^Debian 12$/);
    expect(status(os)).toHaveAttribute('data-tone', 'settled');
    expect(os).toHaveTextContent('15 Dec build');
    expect(os).toHaveTextContent(/Installed (about )?3 hours ago/);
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
    ['installed', 'a', () => [install('a', 200, STATUS.installed(ago(180), USER_ONLY))]],
    ['reinstalled', 'b', () => [A, install('b', 60, STATUS.installed(ago(40), { ...USER_ONLY, address: '' }), replaces('a'))]],
    ['left by a failed reinstall', 'b', () => [A, install('b', 60, STATUS.installed(ago(40), USER_ONLY), replaces('a')), install('c', 30, imageGone(ago(29)), replaces('b'))]],
  ])('names the user and says the address is not known on a system %s', async (_, current, list) => {
    server.machine = running(current);
    server.installs = list();
    const os = await card();
    expect(os).toHaveTextContent("Log in as debian. The address isn't known. Contact support to get it.");
    expect(os).not.toHaveTextContent(/ssh [a-z]|undefined|No login reported|203\.0\.113\.7/);
    expect(os.querySelector('[data-login]')).toBeNull();
    const enabled = within(os).queryAllByRole('button').filter((b) => !b.hasAttribute('disabled')).map((b) => b.textContent);
    expect(enabled).toEqual(['Reinstall']);
    expect(screen.getByTestId('fleet-plugin-machine-status')).toHaveTextContent('Running');
  });

  it('adds the ssh-keygen line after a reinstall, and keeps it after a failed one', async () => {
    server.machine = running('b');
    server.installs = [A, install('b', 60, STATUS.installed(ago(40), LOGIN), replaces('a'))];
    const os = await card();
    expect(within(os).getByText('ssh debian@203.0.113.7')).toBeInTheDocument();
    expect(within(os).getByText('ssh-keygen -R 203.0.113.7')).toBeInTheDocument();
    expect(os).toHaveTextContent(INSTALL_WORDS.hostKeyNote);
    cleanup();
    server.installs.push(install('c', 30, imageGone(ago(29)), replaces('b')));
    const after = await card();
    expect(within(after).getByTestId('fleet-outcome-facts')).toHaveTextContent(INSTALL_RESULT_WORDS.NotAccepted.customer);
    expect(within(after).getByText('ssh-keygen -R 203.0.113.7')).toBeInTheDocument();
  });

  // Coloured by the result: only Failed is red. The ending is said once, in the rows.
  it.each([
    ['Failed', () => notStarted(ago(40)), 'danger', CAUSES.installerNotStarted.message, 'NothingSent'],
    ['Interrupted', () => mayHaveChanged(ago(40)), 'muted', CAUSES.interrupted.message, 'MayHaveChanged'],
    ['NotAccepted', () => imageGone(ago(40)), 'muted', CAUSES.imageUnavailable.message, 'NothingSent'],
    ['NotConfirmed', () => STATUS.failed(ago(40), 4, { result: 'NotConfirmed', cause: CAUSES.firstBoot, diskEffect: 'Written', retry: { safety: 'Unsafe' } }), 'muted', CAUSES.firstBoot.message, 'Written'],
  ] as const)('says how the last attempt ended (%s), with its cause, whose side and the disk, as rows', async (result, ended, tone, cause, disk) => {
    server.installs = [install('a', 60, ended())];
    const os = await card();
    const last = within(os).getByTestId('fleet-outcome-facts');
    expect(within(last).getByTestId('fleet-outcome')).toHaveAttribute('data-tone', tone);
    expect(within(os).getAllByText(INSTALL_RESULT_WORDS[result].customer)).toHaveLength(1);
    expect(last).toHaveTextContent(`Cause${cause}`);
    // The cause says whose side it is on, so the side label isn't shown again.
    expect(last).not.toHaveTextContent(result === 'NotAccepted' ? CAUSE_SIDE_WORDS.NeedsYou.customer : CAUSE_SIDE_WORDS.ProviderSide.customer);
    expect(last).toHaveTextContent(`Disk${DISK_EFFECT_WORDS[disk].label}`);
    expect(within(os).queryByTestId('fleet-last-install')).toBeNull();
    // Only an attempt that ran has steps, and the one it stopped at is marked.
    const steps = within(last).queryAllByTestId('fleet-step');
    expect(steps.length > 0).toBe(result !== 'NotAccepted');
  });

  it('offers Try again only when the outcome says a retry is safe, else what to do instead and why', async () => {
    for (const [ended, button] of [
      [notStarted, ['Try again']],
      [imageGone, ['Install operating system']],
      [mayHaveChanged, ['Reinstall']],
    ] as const) {
      server.installs = [install('a', 60, ended(ago(40)))];
      const os = await card();
      // One control, never a disabled Try again beside it.
      expect(buttons(os)).toEqual(button);
      expect(within(os).queryAllByRole('button', { name: /try again/i }).filter((b) => (b as HTMLButtonElement).disabled)).toHaveLength(0);
      const refused = within(os).queryByTestId('fleet-plugin-retry-refused');
      expect(!!refused).toBe(button[0] !== 'Try again');
      if (refused) expect(refused).toHaveTextContent(/^Can't try the same install again/);
      cleanup();
    }
  });

  // The newest attempt is safe to retry, but an older one may have changed the disk.
  it('offers only Reinstall while the OS is unknown, whatever the newest attempt says', async () => {
    server.installs = [install('a', 90, mayHaveChanged(ago(80))), install('b', 60, notStarted(ago(50)))];
    const os = await card();
    expect(status(os)).toHaveAttribute('data-state', 'Unknown');
    expect(within(os).getByTestId('fleet-outcome-facts')).toHaveTextContent(CAUSES.installerNotStarted.message);
    expect(buttons(os)).toEqual(['Reinstall']);
  });

  it('keeps the old login after a failed reinstall that left the disk alone', async () => {
    server.machine = running('a');
    server.installs = [A, install('b', 60, notStarted(ago(50)), replaces('a'))];
    const os = await card();
    expect(status(os)).toHaveAttribute('data-state', 'Installed');
    expect(within(os).getByTestId('fleet-outcome-facts')).toHaveTextContent(INSTALL_RESULT_WORDS.Failed.customer);
    expect(within(os).getByText('ssh debian@203.0.113.7')).toBeInTheDocument();
  });

  it('shows no login once a reinstall may have changed the disk', async () => {
    server.machine = running('a');
    server.installs = [A, install('b', 60, mayHaveChanged(ago(50)), replaces('a'))];
    const os = await card();
    expect(status(os)).toHaveAttribute('data-state', 'Unknown');
    expect(status(os)).toHaveAttribute('data-tone', 'attention');
    expect(os).not.toHaveTextContent(/ssh /);
    expect(buttons(os)).toEqual(['Reinstall']);
  });

  it('says installs are not set up on a server assigned without an install disk', async () => {
    server.machine = withReasons('', 'AllocationOnly');
    const os = await card();
    expect(os).toHaveTextContent(INSTALL_WORDS.unavailable);
    expect(screen.getByTestId('fleet-plugin-machine-status')).toHaveTextContent('Assigned · on');
    expect(document.body).not.toHaveTextContent(/ready for an operating system|first boot/i);
    expect(buttons(os)).toEqual([]);
  });

  it.each([
    ['nothing', () => []],
    ['an installed system', () => [A]],
    ['a failed install', () => [install('a', 60, notStarted(ago(40)))]],
    ['a waiting install', () => [install('a', 5, STATUS.waiting('AddressUnavailable', ago(5)))]],
    ['a running install', () => [install('a', 5, STATUS.installing(ago(5)))]],
  ])('says the disks are erased on a machine being released, from %s, without a button or login', async (_, list) => {
    server.machine = machine({ currentInstallationRef: { name: 'a' } }, { deletionTimestamp: ago(1) });
    server.installs = list();
    const os = await card();
    expect(status(os)).toHaveAttribute('data-state', 'Erasing');
    expect(os).not.toHaveTextContent(/Not installed|ssh /);
    expect(buttons(os)).toEqual([]);
  });

  // A taken-back or rejected machine never gets a server, so a request would wait for ever.
  it.each([
    ['taken back', () => withReasons('ReclaimedByProvider')],
    ['rejected', () => machine({ conditions: [{ type: 'Accepted', status: 'False', reason: 'QuotaDenied' }] })],
  ])('offers nothing on a machine %s, with or without earlier installs', async (_, gone) => {
    server.machine = gone();
    for (const list of [[], [A], [install('a', 60, notStarted(ago(40)))]]) {
      server.installs = list;
      await expectNoServer();
    }
  });

  describe('before the machine reports its OS status', () => {
    // The machine as served, without the status the projector would add.
    const unreported = (raw: RawMachine) => {
      server.machine = raw;
      server.machineAnswer = () => Response.json(server.machine);
    };

    it.each([
      ['no installs', () => machine(), []],
      ['a current installation', () => running('a'), [A]],
      ['an install that has not ended', () => machine(), [install('d', 5, STATUS.waiting('Delayed', ago(5)))]],
    ] as const)('says the OS is not known yet, and offers nothing, with %s', async (_, raw, list) => {
      unreported(raw());
      server.installs = [...list];
      const os = await card();
      expect(within(os).getByTestId('fleet-plugin-os-unreported')).toHaveTextContent(INSTALL_WORDS.unreported);
      expect(within(os).queryByRole('button', { name: /install|try again/i })).toBeNull();
      expect(screen.getByTestId('fleet-plugin-machine-status')).not.toHaveTextContent(PAGE.readyForSystem);
    });

    it('says nothing of it on a machine being released', async () => {
      unreported(machine({}, { deletionTimestamp: ago(1) }));
      const client = await open();
      await waitFor(() => expect(client.isFetching()).toBe(0));
      expect(screen.queryByTestId('fleet-plugin-os-card')).toBeNull();
    });
  });

  // Fleet writes no OS status before the server is the machine's, so an install that waits shows in History only.
  it.each(['AwaitingDelivery', 'CustodyLost', 'ReclaimedByProvider', 'RecoveredByStaff'])('leaves it to the server card to say there is no server (%s), and offers nothing', async (reason) => {
    server.machine = withReasons(reason);
    for (const list of [[], [A], [install('a', 5, { ...STATUS.waiting('Delayed', ago(5)), machineUID: undefined })]]) {
      server.installs = list;
      await expectNoServer();
    }
  });

  it.each(['Adopted', 'AdoptedUnobserved', 'AdoptedNetworkNotAttached'])('says existing system on a server that ran a workload before (%s), and never offers an install', async (reason) => {
    for (const [list, current] of [
      [[], undefined],
      [[A], 'a'],
      [[install('a', 60, notStarted(ago(40)))], undefined],
    ] as const) {
      server.machine = { ...withReasons('', reason) };
      if (current) server.machine.status = { ...server.machine.status, currentInstallationRef: { name: current } };
      server.installs = [...list];
      const os = await card();
      if (reason === 'Adopted' && !current) expect(status(os)).toHaveTextContent('Existing system');
      expect(os).not.toHaveTextContent('Not installed');
      expect(buttons(os).filter((name) => name !== 'Copy')).toEqual([]);
      cleanup();
    }
  });

  it.each([403, 500])("keeps the machine's OS status when the installs fail to load with a %i, and offers only Retry", async (code) => {
    server.installsAnswer = () => Response.json({ message: SECRET }, { status: code });
    const os = await card();
    expect(status(os)).toHaveAttribute('data-state', 'NotInstalled');
    expect(os).toHaveTextContent("Couldn't refresh the operating system");
    expect(buttons(os)).toEqual(['Retry']);
    expect(document.documentElement.outerHTML).not.toContain(SECRET);
  });

  it('drops the login once the installs may not be read any more', async () => {
    server.machine = running('a');
    server.installs = [A];
    const client = await open();
    await screen.findByText('ssh debian@203.0.113.7');
    server.installsAnswer = () => Response.json({}, { status: 403 });
    await act(() => client.refetchQueries());
    const os = screen.getByTestId('fleet-plugin-os-card');
    await waitFor(() => expect(os).toHaveTextContent("Couldn't refresh the operating system"));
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

  // Only the sentences Fleet writes for a customer show: never another condition's message, a reason code or a kind.
  it("never shows Fleet's other messages or names", async () => {
    server.machine = running('a');
    for (const last of [
      install('b', 5, STATUS.waiting('SomeNewReason', ago(5))),
      install('b', 5, STATUS.installing(ago(5))),
      install('b', 5, notStarted(ago(4))),
    ]) {
      server.installs = [A, last];
      await card();
      const html = document.documentElement.outerHTML;
      expect(html).not.toContain(SECRET);
      expect(html).not.toContain('SomeNewReason');
      expect(html).not.toContain('InstallerNotStarted');
      expect(document.body.textContent).not.toContain('Installation');
      cleanup();
    }
  });
});

describe('the install dialog', () => {
  it('asks for an image and keys only, with no name to type, and says what happens to the disk', async () => {
    const dialog = await openDialog();
    expect(within(dialog).getByRole('heading', { name: 'Install an operating system' })).toBeInTheDocument();
    expect(within(dialog).getAllByRole('combobox')).toHaveLength(1);
    expect(within(dialog).getAllByRole('textbox')).toEqual([field(dialog, /SSH public keys/)]);
    expect(within(dialog).getByRole('checkbox', { name: INSTALL_WORDS.dialog.noKey })).not.toBeChecked();
    const disk = within(dialog).getByTestId('fleet-plugin-install-disk');
    expect(disk).toHaveTextContent(/^Installs to the 960 GB NVMe boot disk$/);
    expect(disk).not.toHaveAttribute('data-warn');
    expect(dialog).toHaveTextContent(INSTALL_WORDS.dialog.otherDrives);
    expect(dialog).not.toHaveTextContent(INSTALL_WORDS.dialog.powersOn);
    expect(submitButton(dialog)).toHaveTextContent(/^Install$/);
  });

  it('posts exactly the request, strictly, under a name of its own, after a dry run', async () => {
    onlyImage();
    const dialog = await openDialog();
    type(field(dialog, /SSH public keys/), `${FIXTURE_KEY}\n`);
    await submit(dialog);
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    const body = server.writes[0]?.body;
    expect(server.writes.map(({ method, url }) => `${method} ${url}`)).toEqual([
      `POST ${INSTALLS}?dryRun=All&fieldValidation=Strict`,
      `POST ${INSTALLS}?fieldValidation=Strict`,
    ]);
    expect(server.writes[1].body).toEqual(body);
    expect(creates()).toEqual([
      {
        method: 'POST',
        url: `${INSTALLS}?fieldValidation=Strict`,
        body: {
          apiVersion: 'metal.datumapis.com/v1alpha1',
          kind: 'Installation',
          metadata: { name: NAME, namespace: 'default' },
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
    ['only images that are withdrawn or not resolved yet', [FIXTURE_IMAGES[3], { ...FIXTURE_IMAGES[0], status: { ...FIXTURE_IMAGES[0].status, resolved: undefined } }]],
  ])('says so and keeps Install off with %s', async (_, images) => {
    server.images = images;
    const dialog = await openDialog();
    expect(within(dialog).getByText('No images are available to this project yet')).toBeInTheDocument();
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
    ['Try again', () => [install('a', 60, notStarted(ago(40)))], { type: 'None' }],
  ])('%s starts from the last image and keys, and names what it replaces', async (button, installs, predecessor) => {
    server.installs = installs();
    const dialog = await openDialog(button);
    expect(within(dialog).getByRole('combobox')).toHaveTextContent('Debian 12');
    expect(field(dialog, /SSH public keys/)).toHaveValue(FIXTURE_KEY);
    await submit(dialog);
    await waitFor(() => expect(creates()).toHaveLength(1));
    expect(creates()[0].body).toMatchObject({ spec: { imageRef: { name: 'debian-12' }, expectedPredecessor: predecessor } });
  });

  it('tries a failed reinstall again as a new install, with its own image and keys, replacing the installed one', async () => {
    const other = `${FIXTURE_KEY}-2`;
    server.machine = running('a');
    server.installs = [
      A,
      install('b', 60, notStarted(ago(40)), { ...replaces('a'), imageRef: { name: 'ubuntu-24-04' }, sshAuthorizedKeys: [other] }),
    ];
    const dialog = await openDialog('Try again');
    expect(within(dialog).getByRole('combobox')).toHaveTextContent('Ubuntu 24.04');
    expect(field(dialog, /SSH public keys/)).toHaveValue(other);
    await submit(dialog);
    await waitFor(() => expect(creates()).toHaveLength(1));
    expect(creates()[0]).toMatchObject({
      method: 'POST',
      url: `${INSTALLS}?fieldValidation=Strict`,
      body: {
        metadata: { name: NAME },
        spec: { imageRef: { name: 'ubuntu-24-04' }, sshAuthorizedKeys: [other], expectedPredecessor: { type: 'Installation', name: 'a' } },
      },
    });
  });

  it('does not fill in an image that is no longer offered', async () => {
    server.machine = running('a');
    server.installs = [install('a', 200, STATUS.installed(ago(180), LOGIN), { imageRef: { name: 'ubuntu-22-04' } })];
    const dialog = await openDialog('Reinstall');
    expect(within(dialog).getByRole('combobox')).toHaveTextContent('Choose an image');
    await submit(dialog);
    expect((await within(dialog).findAllByText('Choose an image')).length).toBeGreaterThan(1);
    expect(server.writes).toEqual([]);
  });

  // A value read at submit would name the install that finished meanwhile, and Fleet would erase it.
  it('asks nothing once what was installed changed after the dialog opened', async () => {
    onlyImage();
    const client = await open();
    fireEvent.click(await screen.findByRole('button', { name: 'Install operating system' }));
    const dialog = await screen.findByRole('dialog');
    await within(dialog).findByRole('combobox');
    type(field(dialog, /SSH public keys/), FIXTURE_KEY);
    server.machine = running('a');
    server.installs = [A];
    await submit(dialog);
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith(INSTALL_WORDS.errors.changed('m')));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(server.writes).toEqual([]);
    void client;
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
      await waitFor(() => expect(creates()).toHaveLength(1));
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
      await waitFor(() => expect(creates()).toHaveLength(1));
      expect(creates()[0].body).toMatchObject({ spec: { sshAuthorizedKeys: [FIXTURE_KEY] } });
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
    server.installs = [install('a', 60, notStarted(ago(40)), { sshAuthorizedKeys: ['-----BEGIN RSA PRIVATE KEY----- ZmFrZQ', FIXTURE_KEY] })];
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
    ['an API that does not know the key field', () => Response.json({ message: `strict decoding error: unknown field "spec.sshAuthorizedKeys" ${SECRET}` }, { status: 400 }), INSTALL_WORDS.errors.refused],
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

  describe('says what happens to the disk', () => {
    it('warns, with a danger button, that a reinstall replaces the installed system and erases the boot disk', async () => {
      server.machine = running('a');
      server.installs = [A];
      const dialog = await openDialog('Reinstall');
      expect(within(dialog).getByRole('heading', { name: 'Reinstall m' })).toBeInTheDocument();
      const disk = within(dialog).getByTestId('fleet-plugin-install-disk');
      expect(disk).toHaveTextContent(/^Replaces Debian 12 \(15 Dec build\) and erases the 960 GB boot disk$/);
      expect(disk).toHaveAttribute('data-warn', 'true');
      expect(submitButton(dialog)).toHaveTextContent(/^Reinstall$/);
      expect(submitButton(dialog).className).toMatch(/danger|destructive/);
      expect(within(dialog).queryByRole('textbox', { name: /confirm/i })).toBeNull();
    });

    it('erases whatever is on the boot disk while the OS is unknown', async () => {
      server.installs = [install('a', 60, mayHaveChanged(ago(40)))];
      const dialog = await openDialog('Reinstall');
      expect(within(dialog).getByTestId('fleet-plugin-install-disk')).toHaveTextContent(/^Erases whatever is on the 960 GB boot disk$/);
    });

    it('says the install powers the server on when power is set to Off, and leaves out other drives on a one-drive server', async () => {
      server.machine = { ...machine({ storage: { drives: [{ name: 'disk-0', sizeBytes: 960e9, type: 'SSD', boot: true }] } }), spec: { ...FIXTURE_MACHINES[0].spec, powerState: 'Off' } };
      const dialog = await openDialog();
      expect(within(dialog).getByTestId('fleet-plugin-install-disk')).toHaveTextContent(/^Installs to the 960 GB SSD boot disk$/);
      expect(dialog).toHaveTextContent(INSTALL_WORDS.dialog.powersOn);
      expect(dialog).not.toHaveTextContent(INSTALL_WORDS.dialog.otherDrives);
    });

    it('names no size for a boot disk the machine does not report', async () => {
      server.machine = machine({ storage: undefined });
      const dialog = await openDialog();
      expect(within(dialog).getByTestId('fleet-plugin-install-disk')).toHaveTextContent(/^Installs to the boot disk$/);
    });
  });

  it('labels images by name, and by build where two share one', async () => {
    const dialog = await openDialog();
    fireEvent.click(within(dialog).getByRole('combobox'));
    const options = (await screen.findAllByRole('option')).map((option) => option.textContent);
    expect(options).toEqual(['Debian 12 · 15 Dec build', 'Ubuntu 24.04', 'Talos v1.14.8', 'Debian 12 · 1 Dec build']);
  });

  describe('SSH keys', () => {
    const talos = () => (server.images = [FIXTURE_IMAGES[2]]);

    it('asks none for an image that takes none, and sends none', async () => {
      talos();
      const dialog = await openDialog();
      expect(within(dialog).queryByRole('textbox')).toBeNull();
      expect(within(dialog).queryByRole('checkbox')).toBeNull();
      expect(within(dialog).getByTestId('fleet-plugin-no-keys')).toHaveTextContent('Talos v1.14.8 takes no SSH keys');
      await submit(dialog);
      await waitFor(() => expect(creates()).toHaveLength(1));
      // Without keys, there is no dry run to make.
      expect(server.writes).toHaveLength(1);
      const { spec } = creates()[0].body as Installation;
      expect(spec).not.toHaveProperty('sshAuthorizedKeys');
      expect(spec).not.toHaveProperty('bootstrapConfigRef');
      expect(spec.imageRef).toEqual({ name: 'talos-1-14-8' });
    });

    it('swaps the keys field for one line when the chosen image takes none, and back', async () => {
      const dialog = await openDialog();
      const choose = async (name: string) => {
        fireEvent.click(within(dialog).getByRole('combobox'));
        fireEvent.click(await screen.findByRole('option', { name }));
      };
      await choose('Debian 12 · 15 Dec build');
      expect(field(dialog, /SSH public keys/)).toBeInTheDocument();
      await choose('Talos v1.14.8');
      expect(await within(dialog).findByTestId('fleet-plugin-no-keys')).toBeInTheDocument();
      expect(within(dialog).queryByRole('textbox')).toBeNull();
      await choose('Ubuntu 24.04');
      expect(field(dialog, /SSH public keys/)).toBeInTheDocument();
    });

    it('never sends an image that takes keys without them by accident', async () => {
      onlyImage();
      const dialog = await openDialog();
      await submit(dialog);
      expect(await within(dialog).findByText(INSTALL_WORDS.keys.none)).toBeInTheDocument();
      expect(server.writes).toEqual([]);
    });

    it('sends none when the customer chooses no SSH key', async () => {
      onlyImage();
      const dialog = await openDialog();
      fireEvent.click(within(dialog).getByRole('checkbox', { name: INSTALL_WORDS.dialog.noKey }));
      await waitFor(() => expect(field(dialog, /SSH public keys/).closest('.hidden')).not.toBeNull());
      await submit(dialog);
      await waitFor(() => expect(creates()).toHaveLength(1));
      expect(creates()[0].body).toMatchObject({ spec: { imageRef: { name: 'debian-12' }, expectedPredecessor: { type: 'None' } } });
      expect((creates()[0].body as Installation).spec).not.toHaveProperty('sshAuthorizedKeys');
    });
  });

  it('asks nothing while another install of the machine has not ended, and names it by its image', async () => {
    // One image to install, and the withdrawn one the other install asked for.
    server.images = [FIXTURE_IMAGES[0], FIXTURE_IMAGES[3]];
    const dialog = await openDialog();
    type(field(dialog, /SSH public keys/), FIXTURE_KEY);
    // Made elsewhere, such as from the command line, before the OS status names it.
    server.machine = machine({ operatingSystem: { state: 'NotInstalled' } });
    server.installs = [install('z', 0, STATUS.waiting('AddressUnavailable', ago(0)), { imageRef: { name: 'ubuntu-22-04' } })];
    await submit(dialog);
    expect(await screen.findByTestId('fleet-plugin-install-error')).toHaveTextContent(INSTALL_WORDS.errors.unfinished('Ubuntu 22.04'));
    expect(server.writes).toEqual([]);
  });

  describe('sends one request', () => {
    async function filled() {
      onlyImage();
      const dialog = await openDialog();
      type(field(dialog, /SSH public keys/), FIXTURE_KEY);
      return dialog;
    }

    it('for a second click while the first is under way', async () => {
      const dialog = await filled();
      let answer = (_: Response) => {};
      const held = new Promise<Response>((resolve) => (answer = resolve));
      server.write = () => (server.writes.length === 1 ? held : Response.json({})) as never;
      await submit(dialog);
      await waitFor(() => expect(server.writes).toHaveLength(1));
      expect(submitButton(dialog)).toBeDisabled();
      fireEvent.click(submitButton(dialog));
      await act(async () => answer(Response.json({})));
      await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
      expect(creates()).toHaveLength(1);
    });

    it('and finds it again after its answer was lost', async () => {
      const dialog = await filled();
      server.write = () => {
        const body = server.writes.at(-1)?.body as Installation;
        // Stored, but the answer never came back.
        if (!server.writes.at(-1)?.url.includes('dryRun=')) server.installs = [...server.installs, { ...body, status: STATUS.waiting('AddressUnavailable', ago(0)) }];
        return Response.json({ message: SECRET }, { status: 504 });
      };
      server.write = ((first) => () => (server.writes.at(-1)?.url.includes('dryRun=') ? Response.json({}) : first()))(server.write);
      await submit(dialog);
      expect(await screen.findByTestId('fleet-plugin-install-error')).toHaveTextContent(INSTALL_WORDS.errors.unconfirmed);
      const sent = creates().length;
      fireEvent.click(submitButton(dialog));
      await waitFor(() => expect(toast.success).toHaveBeenCalledWith('Requested Debian 12 on m'));
      expect(creates()).toHaveLength(sent);
      expect(server.installs).toHaveLength(1);
    });

    it('and counts a create the API says exists, under the same request, as done', async () => {
      const dialog = await filled();
      server.write = () => {
        const last = server.writes.at(-1);
        if (last?.url.includes('dryRun=')) return Response.json({});
        const body = last?.body as Installation;
        server.installAnswer = () => Response.json(body);
        return Response.json({ reason: 'AlreadyExists' }, { status: 409 });
      };
      await submit(dialog);
      await waitFor(() => expect(toast.success).toHaveBeenCalledWith('Requested Debian 12 on m'));
    });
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
