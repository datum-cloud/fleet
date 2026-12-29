import { canCancel, canInstall, failureReason, hasRunningJob, hasSystem, installAction, installsChanging, loginOf, osView, toImage, toInstall, type OsState } from './installs';
import { FIXTURE_MACHINES, fixtureInstalls, fixtureMachines } from './lib/fixtures';
import { FIXTURE_IMAGES, fixtureInstall, fixtureInstallList, installStore, STATUS } from './lib/install-fixtures';
import { isExistingSystem, toMachineDetail, type RawMachine } from './types';
import type { Installation } from '../../shared/installation-api';
import { INSTALL_FAILURE_WORDS, INSTALL_WAIT_WORDS } from '../../shared/wording';
import { describe, expect, it, vi } from 'vitest';

// The install flow is tested with installs on, whatever the page ships with.
const installs = vi.hoisted(() => ({ offered: true }));
vi.mock('./install-switch', () => ({
  get INSTALLS_OFFERED() {
    return installs.offered;
  },
}));

const T = (minute: number) => new Date(Date.UTC(2026, 11, 1, 12, minute)).toISOString();
const LOGIN = { user: 'debian', address: '203.0.113.7' };

const machine = (current?: string, extra: Partial<NonNullable<RawMachine['status']>> = {}) =>
  toMachineDetail({
    ...FIXTURE_MACHINES[0],
    metadata: { name: 'm', uid: 'uid-m', creationTimestamp: T(0) },
    status: { ...FIXTURE_MACHINES[0].status, currentInstallationRef: current ? { name: current } : undefined, ...extra },
  });
const install = (name: string, created: number, status: NonNullable<Installation['status']>, replaces?: string) =>
  fixtureInstall('m', name, T(created), status, replaces ? { expectedPredecessor: { type: 'Installation', name: replaces } } : {});
const view = (m: ReturnType<typeof machine>, ...raw: Installation[]) => osView(m, raw.map(toInstall));

/** The state in one line: its kind and the install it shows. */
const brief = (state: OsState) => [state.kind, 'install' in state ? state.install?.name : undefined];
const failed = (state: OsState) => state as Extract<OsState, { kind: 'failed' }>;

const A = install('a', 1, STATUS.installed(T(5), LOGIN));

describe('which install the card shows', () => {
  it('shows nothing installed without installs', () => {
    expect(view(machine()).state).toEqual({ kind: 'none' });
  });

  it('puts a running install before newer and older ended ones', () => {
    const running = install('b', 10, STATUS.installing(T(11)), 'a');
    const later = install('c', 12, STATUS.refused('ImageWithdrawn', T(13)));
    expect(brief(view(machine('a'), later, A, running).state)).toEqual(['installing', 'b']);
  });

  it('puts the running install before one that waits, whichever was asked for first', () => {
    const waits = install('b', 1, STATUS.waiting('PredecessorInstalling', T(1)));
    const runs = install('c', 2, STATUS.installing(T(2)));
    const { state, second } = view(machine(), waits, runs);
    expect(brief(state)).toEqual(['installing', 'c']);
    expect(second).toBe('waiting');
  });

  it.each(['OvertakenByInstall'])('notes the second of two at once (%s), never as failed', (reason) => {
    for (const status of [STATUS.refused(reason, T(5)), STATUS.failed(reason, T(5))]) {
      const { state, second } = view(machine('a'), A, install('b', 1, status));
      expect(brief(state)).toEqual(['installed', 'a']);
      expect(second).toBe('refused');
    }
  });

  // Such as one from a dialog opened before the last install ended.
  it('notes a second one refused while the first still waits or runs', () => {
    const refused = install('c', 11, STATUS.refused('OvertakenByInstall', T(11)));
    for (const status of [STATUS.installing(T(10)), STATUS.waiting('AddressUnavailable', T(10))]) {
      const { state, second } = view(machine('a'), A, install('b', 10, status, 'a'), refused);
      expect(brief(state)[1]).toBe('b');
      expect(second).toBe('refused');
    }
    // The note stays once the first ends, which is after the refusal.
    expect(view(machine('b'), A, install('b', 10, STATUS.installed(T(20), LOGIN), 'a'), refused).second).toBe('refused');
    // One refused before this install was asked for says nothing about it.
    expect(view(machine('a'), A, install('d', 12, STATUS.installing(T(12)), 'a'), refused).second).toBeUndefined();
  });

  it('puts one with a server job before an older one without', () => {
    const waits = install('b', 1, STATUS.waiting('PredecessorInstalling', T(1)));
    expect(brief(view(machine(), waits, install('c', 2, STATUS.queued(T(2)))).state)).toEqual(['waiting', 'c']);
  });

  it('shows the first as failed when it failed, with the second as a note', () => {
    const { state, second } = view(
      machine(),
      install('a', 1, STATUS.failed('StepFailed', T(5))),
      install('b', 2, STATUS.refused('OvertakenByInstall', T(5)))
    );
    expect(brief(state)).toEqual(['failed', 'a']);
    expect(second).toBe('refused');
  });

  it('drops the note once a later install ends', () => {
    const second = install('b', 1, STATUS.refused('OvertakenByInstall', T(5)));
    const later = install('c', 10, STATUS.installed(T(20), LOGIN), 'a');
    expect(view(machine('c'), A, second, later).second).toBeUndefined();
  });

  it("ignores another machine's installs and those of an older machine of the same name", () => {
    const other = { ...A, status: { ...A.status, machineUID: 'uid-other' } };
    const older = { ...A, metadata: { ...A.metadata, creationTimestamp: '2026-11-01T00:00:00Z' }, status: { ...A.status, machineUID: '' } };
    const elsewhere = { ...A, spec: { ...A.spec, machineRef: { name: 'n' } }, status: { ...A.status, machineUID: undefined } };
    expect(view(machine(), other, older, elsewhere).state).toEqual({ kind: 'none' });
    // Even when the machine names it: something is installed, but not what this record says.
    for (const raw of [other, older, elsewhere]) expect(view(machine('a'), raw).state).toEqual({ kind: 'installed', install: undefined });
  });

  it('takes an install without a machine UID by name when it is not older than the machine', () => {
    const waiting = install('a', 0, { ...STATUS.waiting('Delayed', T(0)), machineUID: undefined });
    expect(brief(view(machine(), waiting).state)).toEqual(['waiting', 'a']);
  });

  it('shows a finished install the machine does not name yet, and says it is not settled', () => {
    expect(view(machine(), A)).toMatchObject({ state: { kind: 'installed' }, settling: true });
    expect(view(machine('a'), A).settling).toBe(false);
    // The page reads again soon until the machine names it.
    expect(installsChanging(machine(), [toInstall(A)])).toBe(true);
    expect(installsChanging(machine('a'), [toInstall(A)])).toBe(false);
  });

  it('shows a newer finished install than the one the machine still names', () => {
    const { state, settling } = view(machine('a'), A, install('b', 10, STATUS.installed(T(20), LOGIN), 'a'));
    expect(brief(state)).toEqual(['installed', 'b']);
    expect(settling).toBe(true);
  });
});

describe('after a failed reinstall', () => {
  const clean = (name: string, created: number) => install(name, created, STATUS.failed('DeviceUnplaced', T(created + 1), 'Unchanged'), 'a');

  it('keeps the old system when nothing since touched the disk', () => {
    const state = failed(view(machine('a'), A, clean('b', 10), install('c', 20, STATUS.refused('ImageWithdrawn', T(21)), 'a')).state);
    expect(state).toMatchObject({ kind: 'failed', reinstall: true, touched: false });
    expect(state.install.name).toBe('c');
    expect(state.previous?.login).toEqual(LOGIN);
  });

  it.each(['MayHaveChanged', 'Installed', 'SomethingNew', undefined])('hides it when any install since did, not only the newest (disk %s)', (disk) => {
    const wrote = install('b', 10, STATUS.failed('StepFailed', T(15), disk), 'a');
    const refused = install('c', 20, STATUS.refused('ImageWithdrawn', T(21)), 'a');
    const state = failed(view(machine('a'), A, wrote, refused).state);
    expect(state.install.name).toBe('c');
    expect(state).toMatchObject({ touched: true, previous: undefined });
  });

  it('hides it when Fleet names a run whose record was deleted', () => {
    const refused = install('c', 20, { ...STATUS.refused('ImageWithdrawn', T(21)), lastRunUID: 'uid-deleted' }, 'a');
    expect(failed(view(machine('a'), A, refused).state)).toMatchObject({ touched: true, previous: undefined });
    const second = install('d', 20, { ...STATUS.refused('OvertakenByInstall', T(21)), lastRunUID: 'uid-deleted' }, 'a');
    expect(view(machine('a'), A, second).state).toMatchObject({ kind: 'installed', install: { login: undefined } });
  });

  it('counts one asked for before the current system that ended after it', () => {
    const late = install('z', 0, STATUS.failed('StepFailed', T(10)));
    expect(failed(view(machine('a'), late, A).state)).toMatchObject({ kind: 'failed', touched: true, previous: undefined });
  });

  it("knows a failed reinstall by what it replaces when the current system's record is gone", () => {
    const again = install('b', 10, STATUS.refused('ImageWithdrawn', T(11)), 'a');
    expect(failed(view(machine('a'), again).state)).toMatchObject({ kind: 'failed', reinstall: true, previous: undefined });
    const unrelated = install('z', 1, STATUS.failed('StepFailed', T(2)));
    expect(view(machine('a'), unrelated).state).toEqual({ kind: 'installed', install: undefined });
  });

  it('forgets failures from before the current system', () => {
    const before = install('z', 0, STATUS.failed('StepFailed', T(1)));
    expect(brief(view(machine('a'), before, A).state)).toEqual(['installed', 'a']);
  });
});

describe('whether the disk was left alone', () => {
  const refused = STATUS.refused('ImageWithdrawn', T(2));
  const resolvedImage = { name: 'debian-12', digest: 'sha256:0' };
  const outcome = (diskEffect: string) => ({ outcome: { result: 'NotAccepted', diskEffect, retry: { safety: 'Safe' }, next: 'TryAgain' } });
  it.each([
    ['a refusal', refused, false],
    ['a refusal that says NothingSent', { ...refused, ...outcome('NothingSent') }, false],
    ['a refusal that says Unchanged', { ...refused, ...outcome('Unchanged'), resolvedImage }, false],
    ['a refusal that says otherwise', { ...refused, ...outcome('MayHaveChanged') }, true],
    ['a refusal with a value this page does not know', { ...refused, ...outcome('SomethingNew') }, true],
    ['a refusal after a server job existed', { ...refused, resolvedImage }, true],
    ['a refusal for a conflict', STATUS.refused('InstallationConflict', T(2)), true],
    ['a failure', STATUS.failed('StepFailed', T(2)), true],
  ])('%s', (_, status, touched) => expect(toInstall(install('a', 1, status)).touchedDisk).toBe(touched));

  it.each([
    ['an unknown predecessor, whose run was deleted', { ...STATUS.refused('OvertakenByInstall', T(2)), lastRunUID: 'uid-deleted' }, 'disk-changed'],
    ['a mismatch that names a deleted run', { ...STATUS.refused('OvertakenByInstall', T(2)), lastRunUID: 'uid-deleted' }, 'disk-changed'],
    ['a mismatch after nothing', { ...STATUS.refused('OvertakenByInstall', T(2)), lastRunUID: 'None' }, 'none'],
  ])('is not claimed when the only record is a second refused with %s', (_, status, kind) => {
    expect(view(machine(), install('b', 1, status))).toEqual({ state: { kind }, second: 'refused', settling: false });
  });

  it('hides the login after a second whose earlier run was deleted', () => {
    const second = install('b', 10, { ...STATUS.refused('OvertakenByInstall', T(11)), lastRunUID: 'uid-deleted' }, 'a');
    expect(view(machine('a'), A, second).state).toMatchObject({ kind: 'installed', install: { name: 'a', login: undefined } });
  });
});

describe('the login', () => {
  const login = (value: unknown) => toInstall(install('a', 1, STATUS.installed(T(5), value as never))).login;

  it.each([LOGIN, { user: '_svc-1', address: '2001:db8::7' }])('accepts %o', (value) => expect(login(value)).toEqual(value));

  it.each([{ user: 'debian' }, { user: 'debian', address: '' }])('accepts %o, whose address is not known', (value) =>
    expect(login(value)).toEqual({ user: 'debian' })
  );

  it.each([
    { user: 'debian; rm -rf /', address: '203.0.113.7' },
    { user: '-oProxyCommand=x', address: '203.0.113.7' },
    { user: 'Debian', address: '203.0.113.7' },
    { user: 'debian\n', address: '203.0.113.7' },
    { user: 'debian', address: '203.0.113.7\n' },
    { user: 'debian', address: 'host.example.com' },
    { user: 'debian', address: '203.0.113.256' },
    { user: 'debian', address: '203.0.113' },
    { user: 'debian', address: '203.0.113.7 -oProxyCommand=x' },
    { user: 'debian', address: '2001:db8::7::1' },
    { user: 'debian', address: ':' },
    { user: 'debian', address: 2 },
    { user: 1, address: 2 },
    { user: 'Debian' },
    { address: '203.0.113.7' },
    undefined,
  ])('treats %o as not reported', (value) => expect(login(value)).toBeUndefined());
});

describe('what the page offers', () => {
  it('offers Cancel only while no server job shows', () => {
    const can = (status: NonNullable<Installation['status']> | undefined) => canCancel(toInstall({ ...install('a', 1, {}), status }));
    expect(can(undefined)).toBe(true);
    expect(can(STATUS.waiting('AddressUnavailable', T(1)))).toBe(true);
    expect(can({ ...STATUS.waiting('Delayed', T(1)), resolvedImage: { name: 'x', digest: 'y' } })).toBe(false);
    expect(can(STATUS.queued(T(1)))).toBe(false);
    expect(can(STATUS.installing(T(1)))).toBe(false);
    expect(can({ phase: 'SomethingNew' })).toBe(false);
    const deleting = install('a', 1, STATUS.waiting('AddressUnavailable', T(1)));
    expect(canCancel(toInstall({ ...deleting, metadata: { ...deleting.metadata, deletionTimestamp: T(2) } }))).toBe(false);
    // Without both, the delete could not be held to the version the page shows.
    for (const missing of ['uid', 'resourceVersion']) {
      expect(canCancel(toInstall({ ...deleting, metadata: { ...deleting.metadata, [missing]: undefined } }))).toBe(false);
    }
  });

  it('counts a queued or running job, not a request without one, as an install the release waits for', () => {
    const running = (status: NonNullable<Installation['status']>) => hasRunningJob(machine(), [toInstall(install('a', 1, status))]);
    expect(running(STATUS.installing(T(1)))).toBe(true);
    expect(running(STATUS.queued(T(1)))).toBe(true);
    expect(running(STATUS.waiting('AddressUnavailable', T(1)))).toBe(false);
    expect(running(STATUS.installed(T(1)))).toBe(false);
  });

  const conditions = (...list: [string, 'True' | 'False', string][]) =>
    machine('a', { conditions: list.map(([type, status, reason]) => ({ type, status, reason })) });

  it('offers no install on a machine taken back or rejected, and shows no login there', () => {
    for (const gone of [
      conditions(['Accepted', 'True', ''], ['Bound', 'False', 'ReclaimedByProvider']),
      conditions(['Accepted', 'True', ''], ['Ready', 'False', 'ReclaimedByProvider']),
      conditions(['Accepted', 'True', ''], ['Bound', 'False', 'RecoveredByStaff']),
      conditions(['Accepted', 'True', ''], ['Ready', 'False', 'RecoveredByStaff']),
      conditions(['Accepted', 'False', 'QuotaDenied']),
    ]) {
      expect(canInstall(gone)).toBe(false);
      expect(view(gone, A).state).toEqual({ kind: 'no-server' });
      // Its login stays hidden while its owner releases it.
      expect(view({ ...gone, deletingSince: T(30) }, A).state).toEqual({ kind: 'no-server' });
    }
  });

  it('shows an install that ended because the server was taken back, whatever the machine says yet, and offers nothing', () => {
    const refused = install('b', 30, STATUS.refused('ServerTakenBack', T(31)));
    const recovered = conditions(['Accepted', 'True', ''], ['Bound', 'False', 'RecoveredByStaff']);
    for (const target of [recovered, { ...recovered, deletingSince: T(40) }, machine('a')]) {
      const shown = view(target, A, install('c', 20, STATUS.refused('ServerTakenBack', T(21))), refused);
      expect(shown.state).toMatchObject({ kind: 'taken-back', install: { name: 'b', touchedDisk: false } });
      expect(installAction(target, shown)).toBeUndefined();
      expect(loginOf(shown)).toBeUndefined();
      expect(hasSystem(shown)).toBe(false);
    }
  });

  it.each(['AwaitingDelivery', 'InsufficientCapacity', 'CustodyLost', undefined])('offers no install and shows no login while not bound (%s)', (reason) => {
    const unbound = reason ? conditions(['Accepted', 'True', ''], ['Bound', 'False', reason]) : machine('a', { conditions: [] });
    expect(canInstall(unbound)).toBe(false);
    for (const installs of [[], [A], [install('b', 10, STATUS.failed('StepFailed', T(20)))]]) {
      expect(view(unbound, ...installs).state).toEqual({ kind: 'no-server' });
    }
    expect(brief(view(unbound, install('b', 10, STATUS.waiting('Delayed', T(10)))).state)).toEqual(['waiting', 'b']);
    // Being released, it keeps its last state, unless it lost the server: then the login may lead to someone else's.
    expect(view({ ...machine(undefined, { conditions: unbound.conditions }), deletingSince: T(30) }).state).toEqual({ kind: 'no-server' });
    const released = view({ ...unbound, deletingSince: T(30) }, A).state;
    if (reason === 'CustodyLost') expect(released).toEqual({ kind: 'no-server' });
    else expect(brief(released)).toEqual(['installed', 'a']);
  });

  it.each(['Adopted', 'AdoptedUnobserved', 'AdoptedNetworkNotAttached'])('offers no install on a server that ran a workload before (%s)', (reason) => {
    expect(canInstall(conditions(['Bound', 'True', 'MachineAllocationActive'], ['Ready', 'True', reason]))).toBe(false);
    expect(canInstall(conditions(['Bound', 'True', 'MachineAllocationActive'], ['Ready', 'True', 'ServerHandedOver']))).toBe(true);
  });
});

describe('while no installs are offered', () => {
  it('offers no install, reinstall or retry', () => {
    const cases = [
      [machine(), []],
      [machine('a'), [A]],
      [machine(), [install('b', 10, STATUS.failed('StepFailed', T(20)))]],
    ] as const;
    const actions = () => cases.map(([target, list]) => installAction(target, view(target, ...list)));
    expect(actions()).toEqual(['install', 'reinstall', 'retry']);
    installs.offered = false;
    expect(actions()).toEqual([undefined, undefined, undefined]);
    installs.offered = true;
  });
});

describe('images', () => {
  it('offers only images that are published now and take SSH keys', () => {
    expect(FIXTURE_IMAGES.map(toImage)).toEqual([
      { name: 'debian-12', label: 'Debian 12', offered: true },
      { name: 'ubuntu-24-04', label: 'Ubuntu 24.04', offered: true },
      { name: 'debian-11', label: 'Debian 11', offered: false },
      { name: 'ubuntu-22-04', label: 'Ubuntu 22.04', offered: false },
    ]);
    const [debian] = FIXTURE_IMAGES;
    const resolved = debian.status?.resolved as NonNullable<NonNullable<typeof debian.status>['resolved']>;
    for (const changed of [{ bootstrapFormats: undefined }, { bootstrapFormats: ['Ignition'] }, { loginUser: undefined }, { loginUser: 'Not a user' }]) {
      expect(toImage({ ...debian, status: { ...debian.status, resolved: { ...resolved, ...changed } } }).offered).toBe(false);
    }
    expect(toImage({ ...debian, metadata: { ...debian.metadata, deletionTimestamp: T(1) } }).offered).toBe(false);
    expect(toImage({ metadata: { name: 'new' }, spec: {} })).toEqual({ name: 'new', label: 'new', offered: false });
  });
});

it('has no API names in the words for waits and failures', () => {
  for (const word of [...Object.values(INSTALL_WAIT_WORDS), ...Object.values(INSTALL_FAILURE_WORDS)]) {
    expect(word).not.toMatch(/Installation\b|spec\.|status\.|expectedPredecessor|BMC/);
  }
});

it.each([true, false])('says why Fleet refused an install over a workload, and where to ask, with installs offered: %s', (offered) => {
  installs.offered = offered;
  expect(failureReason(toInstall(install('a', 1, STATUS.refused('WorkloadNotAcknowledged', T(2)))))).toMatch(/already running a workload.*datumctl metal install with --replace-workload/);
  expect(failureReason(toInstall(install('a', 1, STATUS.refused('SSHKeyInvalid', T(2))))).includes('Try again')).toBe(offered);
  installs.offered = true;
});

it("gives each fixture login the user of its install's image", () => {
  vi.useFakeTimers();
  try {
    const store = installStore({ hasServer: () => true, onInstalled: () => {} });
    const spec = { machineRef: { name: 'os-none' }, imageRef: { name: 'ubuntu-24-04' }, expectedPredecessor: { type: 'None' as const } };
    store.create({ apiVersion: 'metal.datumapis.com/v1alpha1', kind: 'Installation', metadata: { generateName: 'os-none-', namespace: 'default' }, spec });
    vi.runAllTimers();
    expect(store.list().at(-1)?.status?.login?.user).toBe('ubuntu');
    for (const { spec: { imageRef }, status } of fixtureInstallList()) {
      if (status?.login?.user) expect(imageRef.name).toMatch(new RegExp(`^${status.login.user}-`));
    }
  } finally {
    vi.useRealTimers();
  }
});

it('has a fixture machine for an existing system, a changed disk and no server', () => {
  const fixture = (name: string) => {
    const found = toMachineDetail(fixtureMachines.list().find((m) => m.metadata.name === name) as RawMachine);
    return { kind: osView(found, fixtureInstalls.list().map(toInstall)).state.kind, existing: isExistingSystem(found), offered: canInstall(found) };
  };
  expect(fixture('os-existing-system')).toEqual({ kind: 'none', existing: true, offered: false });
  expect(fixture('os-disk-changed')).toEqual({ kind: 'disk-changed', existing: false, offered: true });
  expect(fixture('os-taken-back')).toEqual({ kind: 'no-server', existing: false, offered: false });
});
