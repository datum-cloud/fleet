import { canCancel, canInstall, hasRunningJob, installAction, installsChanging, namedInstall, toImage, toInstall } from './installs';
import { FIXTURE_MACHINES, fixtureInstalls, fixtureMachines } from './lib/fixtures';
import { CAUSES, FIXTURE_IMAGES, fixtureInstall, fixtureInstallList, installStore, STATUS } from './lib/install-fixtures';
import { isExistingSystem, toMachineDetail, type RawMachine } from './types';
import type { MachineOperatingSystem } from '../../shared/fleet-api';
import type { Installation } from '../../shared/installation-api';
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
const ref = (name: string) => ({ installationRef: { name } });
const withOs = (operatingSystem: MachineOperatingSystem, current?: string) => machine(current, { operatingSystem });

const A = install('a', 1, STATUS.installed(T(5), LOGIN));

describe('an install as the page reads it', () => {
  it.each([
    [STATUS.waiting('AddressUnavailable', T(1)), 'waiting', false],
    [STATUS.queued(T(1)), 'installing', true],
    [STATUS.installing(T(1)), 'installing', true],
    [STATUS.installed(T(5), LOGIN), 'ended', true],
    [STATUS.failed(T(5), 2, { cause: CAUSES.installerNotStarted }), 'ended', true],
    [{ ...STATUS.installed(T(5)), phase: 'Replaced' }, 'ended', true],
    [{ phase: 'SomethingNew' }, 'waiting', true],
  ] as const)('reads %o as %s, with a job: %s', (status, phase, hasJob) => {
    expect(toInstall(install('a', 1, status as never))).toMatchObject({ phase, hasJob });
  });

  it('finds the install the OS status names only when it is this machine\'s', () => {
    const list = [A, fixtureInstall('other', 'b', T(1), STATUS.installed(T(5)))].map(toInstall);
    expect(namedInstall(machine(), list, 'a')?.name).toBe('a');
    expect(namedInstall(machine(), list, 'b')).toBeUndefined();
    expect(namedInstall(machine(), list, undefined)).toBeUndefined();
    expect(namedInstall(machine(), undefined, 'a')).toBeUndefined();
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
    machine('a', { conditions: list.map(([type, status, reason]) => ({ type, status, reason })), operatingSystem: { state: 'Installed', current: ref('a') } });

  it('offers no install on a machine taken back or rejected', () => {
    for (const gone of [
      conditions(['Accepted', 'True', ''], ['Bound', 'False', 'ReclaimedByProvider']),
      conditions(['Accepted', 'True', ''], ['Ready', 'False', 'ReclaimedByProvider']),
      conditions(['Accepted', 'True', ''], ['Bound', 'False', 'RecoveredByStaff']),
      conditions(['Accepted', 'True', ''], ['Ready', 'False', 'RecoveredByStaff']),
      conditions(['Accepted', 'False', 'QuotaDenied']),
    ]) {
      expect(canInstall(gone)).toBe(false);
      expect(installAction(gone, [toInstall(A)])).toBeUndefined();
    }
  });

  it.each(['AwaitingDelivery', 'InsufficientCapacity', 'CustodyLost', undefined])('offers no install while not bound (%s)', (reason) => {
    const unbound = reason ? conditions(['Accepted', 'True', ''], ['Bound', 'False', reason]) : machine('a', { conditions: [] });
    expect(canInstall(unbound)).toBe(false);
    expect(installAction(unbound, [toInstall(A)])).toBeUndefined();
  });

  it.each(['Adopted', 'AdoptedUnobserved', 'AdoptedNetworkNotAttached'])('offers no install on a server that ran a workload before (%s)', (reason) => {
    expect(canInstall(conditions(['Bound', 'True', 'MachineAllocationActive'], ['Ready', 'True', reason]))).toBe(false);
    expect(canInstall(conditions(['Bound', 'True', 'MachineAllocationActive'], ['Ready', 'True', 'ServerHandedOver']))).toBe(true);
  });

  it('offers nothing on a machine being released', () => {
    expect(installAction({ ...withOs({ state: 'Installed', current: ref('a') }, 'a'), deletingSince: T(30) }, [toInstall(A)])).toBeUndefined();
  });
});

describe('the install the page offers, from the OS status', () => {
  const failedSafe = install('b', 10, STATUS.failed(T(20), 2, { cause: CAUSES.installerNotStarted }));
  const failedUnsafe = install('c', 10, STATUS.failed(T(20), 3, { cause: CAUSES.interrupted, retry: { safety: 'Unsafe' }, diskEffect: 'MayHaveChanged' }));
  const failure = (name: string) => ({ ...ref(name), outcome: 'Failed', endedAt: T(20) });

  it.each([
    ['nothing installed', { state: 'NotInstalled' }, [], 'install'],
    ['installed', { state: 'Installed', current: ref('a') }, [A], 'reinstall'],
    ['a safe failure', { state: 'NotInstalled', lastFailure: failure('b') }, [failedSafe], 'retry'],
    ['an unsafe failure', { state: 'Unknown', lastFailure: failure('c') }, [failedUnsafe], 'reinstall'],
    ['a safe failure after one that may have changed the disk', { state: 'Unknown', lastFailure: failure('b') }, [failedSafe], 'reinstall'],
    ['a failure it could not read', { state: 'NotInstalled', lastFailure: failure('gone') }, [], 'install'],
    ['an install waiting', { state: 'Waiting', attempt: ref('d') }, [], undefined],
    ['an install running', { state: 'Installing', attempt: ref('d') }, [], undefined],
    ['a reinstall running', { state: 'Reinstalling', current: ref('a'), attempt: ref('d') }, [A], undefined],
    ['the disks erasing', { state: 'Erasing' }, [], undefined],
  ] as const)('offers for %s: %s', (_, os, list, action) => {
    expect(installAction(withOs(os as MachineOperatingSystem), list.map(toInstall))).toBe(action);
  });

  it('offers nothing without an OS status', () => {
    expect(installAction(machine(), [])).toBeUndefined();
  });

  it('reads again while an install waits or runs, or the disks erase', () => {
    for (const state of ['Waiting', 'Installing', 'Reinstalling', 'Erasing']) expect(installsChanging(withOs({ state }), [])).toBe(true);
    for (const state of ['NotInstalled', 'Installed', 'Unknown', 'ExistingSystem']) expect(installsChanging(withOs({ state }), [toInstall(A)])).toBe(false);
    // An install the status does not show yet still counts.
    expect(installsChanging(withOs({ state: 'Installed' }), [toInstall(install('e', 30, STATUS.waiting('AddressUnavailable', T(30))))])).toBe(true);
    expect(installsChanging(withOs({ state: 'Installed' }), [toInstall(fixtureInstall('other', 'f', T(30), STATUS.installing(T(30))))])).toBe(false);
  });
});

describe('while no installs are offered', () => {
  it('still decides the install, reinstall or retry, which the page shows as a command', () => {
    const failed = install('b', 10, STATUS.failed(T(20), 2, { cause: CAUSES.installerNotStarted }));
    const cases = [
      [withOs({ state: 'NotInstalled' }), []],
      [withOs({ state: 'Installed', current: ref('a') }, 'a'), [A]],
      [withOs({ state: 'NotInstalled', lastFailure: { ...ref('b'), outcome: 'Failed' } }), [failed]],
    ] as const;
    const actions = () => cases.map(([target, list]) => installAction(target, list.map(toInstall)));
    installs.offered = false;
    expect(actions()).toEqual(['install', 'reinstall', 'retry']);
    installs.offered = true;
  });
});

describe('images', () => {
  it('offers only images that are published now and take SSH keys', () => {
    expect(FIXTURE_IMAGES.map(toImage)).toEqual([
      { name: 'debian-12', label: 'Debian 12', offered: true, takesKeys: true },
      { name: 'ubuntu-24-04', label: 'Ubuntu 24.04', offered: true, takesKeys: true },
      { name: 'debian-11', label: 'Debian 11', offered: false, takesKeys: false },
      { name: 'ubuntu-22-04', label: 'Ubuntu 22.04', offered: false, takesKeys: true },
    ]);
    const [debian] = FIXTURE_IMAGES;
    const resolved = debian.status?.resolved as NonNullable<NonNullable<typeof debian.status>['resolved']>;
    for (const changed of [{ bootstrapFormats: undefined }, { bootstrapFormats: ['Ignition'] }, { loginUser: undefined }, { loginUser: 'Not a user' }]) {
      expect(toImage({ ...debian, status: { ...debian.status, resolved: { ...resolved, ...changed } } }).offered).toBe(false);
    }
    expect(toImage({ ...debian, metadata: { ...debian.metadata, deletionTimestamp: T(1) } }).offered).toBe(false);
    expect(toImage({ metadata: { name: 'new' }, spec: {} })).toEqual({ name: 'new', label: 'new', offered: false, takesKeys: false });
  });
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

it('has fixture machines for an existing system, a changed disk and no server', () => {
  const fixture = (name: string) => {
    const found = toMachineDetail(fixtureMachines.list().find((m) => m.metadata.name === name) as RawMachine);
    return { state: found.os?.state, existing: isExistingSystem(found), offered: canInstall(found) };
  };
  expect(fixtureInstalls.list().length).toBeGreaterThan(0);
  expect(fixture('os-existing-system')).toEqual({ state: 'ExistingSystem', existing: true, offered: false });
  expect(fixture('os-taken-back')).toEqual({ state: undefined, existing: false, offered: false });
});
