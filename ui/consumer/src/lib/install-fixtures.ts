import { ApiError } from './api-error';
import type { Condition } from '../../../shared/conditions';
import { MACHINE_FINALIZER, type Hardware, type MachineDrive, type MachineOperatingSystem, type MachineOSImage, type NetworkInterfaceStatus } from '../../../shared/fleet-api';
import {
  BOOTSTRAP_NOCLOUD,
  INSTALLATION_DISK_EFFECT,
  SSH_KEYS_BOOTSTRAP,
  type Installation,
  type MachineImage,
  type NewInstallation,
} from '../../../shared/installation-api';
import { ALLOCATION_ONLY_REASON } from '../../../shared/wording';
import { isExistingSystem, serverGone, type RawMachine } from '../types';

// One synthetic Machine and its Installations for each state of the Operating
// system slot. The statuses are what internal/staging/installation.go writes,
// with the login and disk fields. Addresses
// are documentation ranges (RFC 5737, RFC 3849).

/** A public key with every byte zero, so it belongs to no one. */
export const FIXTURE_KEY = `ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAI${'A'.repeat(43)} alice@example.com`;

const DIGEST = `sha256:${'0'.repeat(64)}`;
const MINUTE = 60_000;
const ago = (minutes: number) => new Date(Date.now() - minutes * MINUTE).toISOString();

const image = (name: string, family: string, version: string, available = true, loginUser: string | undefined = family, buildDate = '2026-12-15'): MachineImage => ({
  metadata: { name, namespace: 'default' },
  spec: { source: { publisherRef: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: 'datum-cloud' }, name } },
  status: {
    resolved: {
      family,
      version,
      displayName: `${family.charAt(0).toUpperCase()}${family.slice(1)} ${version}`,
      buildDate,
      architecture: 'amd64',
      firmwareModes: ['UEFI'],
      digest: DIGEST,
      bootstrapFormats: [BOOTSTRAP_NOCLOUD],
      ...(loginUser && { loginUser }),
    },
    conditions: [{ type: 'Available', status: available ? 'True' : 'False', reason: available ? 'Published' : 'Withdrawn' }],
  },
});

/** Two images a customer can install, one without a login user, which takes no SSH keys, and one withdrawn. */
export const FIXTURE_IMAGES: MachineImage[] = [
  image('debian-12', 'debian', '12'),
  image('ubuntu-24-04', 'ubuntu', '24.04'),
  image('debian-11', 'debian', '11', true, ''),
  image('ubuntu-22-04', 'ubuntu', '22.04', false),
];

/** The project with this name has no images, so its install dialog says so. */
export const FIXTURE_PROJECT_WITHOUT_IMAGES = 'no-images';

export const fixtureImages = (projectId: string): MachineImage[] =>
  projectId === FIXTURE_PROJECT_WITHOUT_IMAGES ? [] : FIXTURE_IMAGES;

type Status = NonNullable<Installation['status']>;
type Outcome = NonNullable<Status['outcome']>;
type StepName = 'WaitingForSite' | 'PreparingServer' | 'StartingInstaller' | 'WritingDisk' | 'FirstBoot';

const MESSAGE = 'Operator text about device-example that no customer may read.';
const conditions = (accepted: Condition['status'], ready: Condition['status'], reason: string, time: string, message = MESSAGE): Condition[] => [
  { type: 'Accepted', status: accepted, reason: accepted === 'True' ? 'OperationAdmitted' : reason, message, lastTransitionTime: time },
  { type: 'Ready', status: ready, reason, message, lastTransitionTime: time },
];

/** Fleet's fixed sentence for each waiting reason (operations WaitingMessages). */
export const WAITING_MESSAGES: Record<string, string> = {
  PredecessorInstalling: 'Waiting for the install before it to finish.',
  ServerBusy: 'Waiting for earlier work on this server to finish.',
  ServerCheck: 'Datum is checking the server before the install starts.',
  SiteUnavailable: "The server's site isn't ready yet. Datum keeps trying.",
  AddressUnavailable: 'Waiting for the network address the install needs.',
  WaitingForSite: 'Waiting for the site to start the install.',
  Delayed: "Datum couldn't start the install yet. It keeps trying.",
};

const STEPS: StepName[] = ['WaitingForSite', 'PreparingServer', 'StartingInstaller', 'WritingDisk', 'FirstBoot'];
// Minutes each customer step takes in the fixtures.
const STEP_MINUTES = [0.5, 1.2, 2.6, 9.5, 4.8];

/**
 * The five customer steps from `start`: those before `at` done, `at` in
 * `state`, the rest pending. `at` past the last means every step is done.
 */
export function fixtureProgress(start: string, at: number, state = 'Running', report?: { lastReportAt?: string; deadline?: string; stepDeadline?: string }): NonNullable<Status['progress']> {
  let t = Date.parse(start);
  const steps = STEPS.map((name, index) => {
    const startedAt = index <= at ? new Date(t).toISOString() : undefined;
    const endedAt = index < at ? new Date((t += STEP_MINUTES[index] * MINUTE)).toISOString() : undefined;
    return { name, state: index < at ? 'Done' : index === at ? state : 'Pending', startedAt, endedAt };
  });
  return { steps, reportExpected: state === 'Running' && (at === 2 || at === 3), ...report };
}

const outcome = (result: string, extra: Partial<Outcome> = {}): Outcome => ({ result, diskEffect: INSTALLATION_DISK_EFFECT.nothingSent, retry: { safety: 'Safe' }, next: 'None', ...extra });

// The status Fleet writes for each stage of an install.
export const STATUS = {
  waiting: (reason: string, time: string): Status => ({ phase: 'Pending', conditions: conditions('Unknown', 'False', reason, time, WAITING_MESSAGES[reason]) }),
  /** Admitted, and waiting for the server. */
  queued: (time: string): Status => ({
    phase: 'Installing',
    resolvedImage: { name: 'debian-12', digest: DIGEST, displayName: 'Debian 12', buildDate: '2026-12-15' },
    conditions: conditions('Unknown', 'False', 'ServerBusy', time, WAITING_MESSAGES.ServerBusy),
  }),
  /** Running in customer step `at`. */
  installing: (time: string, at = 3, report: { lastReportAt?: string } = { lastReportAt: ago(0.7) }): Status => ({
    phase: 'Installing',
    resolvedImage: { name: 'debian-12', digest: DIGEST, displayName: 'Debian 12', buildDate: '2026-12-15' },
    progress: fixtureProgress(time, at, 'Running', { ...report, deadline: new Date(Date.parse(time) + 60 * MINUTE).toISOString() }),
    conditions: conditions('True', 'False', 'Installing', time),
  }),
  installed: (time: string, login?: Status['login']): Status => ({
    phase: 'Ready',
    resolvedImage: { name: 'debian-12', digest: DIGEST, displayName: 'Debian 12', buildDate: '2026-12-15' },
    completedAt: time,
    outcome: outcome('Installed', { stoppedAt: 'FirstBoot', diskEffect: INSTALLATION_DISK_EFFECT.written }),
    progress: fixtureProgress(new Date(Date.parse(time) - 18 * MINUTE).toISOString(), STEPS.length),
    login,
    conditions: conditions('True', 'True', 'FirstBootVerified', time),
  }),
  /** A job that ran and ended in customer step `at` without success. */
  failed: (time: string, at: number, ended: Partial<Outcome> & { cause: Outcome['cause'] }): Status => ({
    phase: 'Failed',
    resolvedImage: { name: 'debian-12', digest: DIGEST, displayName: 'Debian 12', buildDate: '2026-12-15' },
    completedAt: time,
    outcome: outcome('Failed', { stoppedAt: STEPS[at], next: 'TryAgain', ...ended }),
    progress: fixtureProgress(new Date(Date.parse(time) - 15 * MINUTE).toISOString(), at, ended.result === 'Interrupted' || ended.result === 'NotConfirmed' ? 'Unknown' : 'Failed'),
    conditions: conditions('True', 'False', ended.cause?.reason ?? 'Unknown', time, ended.cause?.message),
  }),
  /** Refused before a job existed: Install not accepted. */
  refused: (time: string, cause: NonNullable<Outcome['cause']>, retry: Outcome['retry'], next: string): Status => ({
    phase: 'Failed',
    completedAt: time,
    outcome: outcome('NotAccepted', { cause, retry, next }),
    conditions: conditions('False', 'False', cause.reason, time, cause.message),
  }),
};

/** Causes as Fleet words them for a customer (internal/custody/outcome.go). */
export const CAUSES = {
  installerNotStarted: { reason: 'InstallerNotStarted', side: 'ProviderSide', message: "The server didn't start the installer." },
  interrupted: { reason: 'Interrupted', side: 'ProviderSide', message: "The install was interrupted on Datum's side." },
  firstBoot: { reason: 'FirstBootNotConfirmed', side: 'ProviderSide', message: "The installed system didn't report from its first boot." },
  imageUnavailable: { reason: 'ImageUnavailable', side: 'NeedsYou', message: "This image isn't available any more." },
  overtaken: { reason: 'OvertakenByInstall', side: 'NeedsYou', message: 'Another install on this machine came first.' },
  takenBack: { reason: 'ServerTakenBack', side: 'ProviderSide', message: 'The provider took the server back before the install started.' },
} as const;

const DISK_CHANGED = "The disk may have changed. Reinstall to replace what's on it.";

export function fixtureInstall(
  machine: string,
  name: string,
  createdAt: string,
  status: Status,
  spec: Partial<Installation['spec']> = {}
): Installation {
  return {
    apiVersion: 'metal.datumapis.com/v1alpha1',
    kind: 'Installation',
    metadata: { name, namespace: 'default', uid: `uid-${name}`, resourceVersion: '1', creationTimestamp: createdAt },
    spec: {
      machineRef: { name: machine },
      imageRef: { name: 'debian-12' },
      bootstrapConfigRef: { name: SSH_KEYS_BOOTSTRAP },
      sshAuthorizedKeys: [FIXTURE_KEY],
      expectedPredecessor: { type: 'None' },
      ...spec,
    },
    status: { machineUID: `uid-${machine}`, ...status },
  };
}

const loginFor = (image: string) => ({
  user: FIXTURE_IMAGES.find(({ metadata }) => metadata.name === image)?.status?.resolved?.loginUser ?? 'debian',
  address: '203.0.113.7',
});
const LOGIN = loginFor('debian-12');
const DAY = 24 * 60;
const replaces = (name: string): Partial<Installation['spec']> => ({ expectedPredecessor: { type: 'Installation', name } });

// Fleet accepts an install about a minute after the request, long before it ends.
function acceptedEarlier(install: Installation): Installation {
  const { completedAt, conditions } = install.status ?? {};
  if (!completedAt) return install;
  const lastTransitionTime = new Date(Date.parse(install.metadata.creationTimestamp ?? '') + MINUTE).toISOString();
  return {
    ...install,
    status: { ...install.status, conditions: conditions?.map((c) => (c.type === 'Accepted' ? { ...c, lastTransitionTime } : c)) },
  };
}

/** Installs of the machines below, and of train-03, whose install is running. */
export function fixtureInstallList(): Installation[] {
  const unsafe = { safety: 'Unsafe', reason: DISK_CHANGED };
  return [
    fixtureInstall('train-03', 'train-03-a1', ago(13), STATUS.installing(ago(12))),
    fixtureInstall('os-stalled', 'os-stalled-a1', ago(40), STATUS.installing(ago(38), 2, { lastReportAt: ago(14) })),
    fixtureInstall('os-starting', 'os-starting-a1', ago(3), STATUS.installing(ago(2), 1, {})),
    fixtureInstall('os-waiting', 'os-waiting-a1', ago(2), STATUS.waiting('AddressUnavailable', ago(2))),
    fixtureInstall('build-runner', 'build-runner-a1', ago(25), STATUS.waiting('Delayed', ago(25))),
    fixtureInstall('os-queued', 'os-queued-a1', ago(4), STATUS.queued(ago(3))),
    fixtureInstall('os-installed', 'os-installed-a1', ago(3 * DAY), STATUS.installed(ago(3 * DAY - 18), LOGIN)),
    fixtureInstall('release-blocked-installed', 'release-blocked-installed-a1', ago(3 * DAY), STATUS.installed(ago(3 * DAY - 18), LOGIN)),
    fixtureInstall('release-unproven-installed', 'release-unproven-installed-a1', ago(3 * DAY), STATUS.installed(ago(3 * DAY - 18), LOGIN)),
    fixtureInstall('os-no-login', 'os-no-login-a1', ago(3 * DAY), STATUS.installed(ago(3 * DAY - 18))),
    fixtureInstall('os-no-address', 'os-no-address-a1', ago(3 * DAY), STATUS.installed(ago(3 * DAY - 18), { user: LOGIN.user })),
    fixtureInstall('os-reinstalled', 'os-reinstalled-a1', ago(5 * DAY), { ...STATUS.installed(ago(5 * DAY - 18), LOGIN), phase: 'Replaced', replacedBy: { name: 'os-reinstalled-a2' }, replacedAt: ago(DAY - 18) }),
    fixtureInstall('os-reinstalled', 'os-reinstalled-a2', ago(DAY), STATUS.installed(ago(DAY - 18), loginFor('ubuntu-24-04')), {
      ...replaces('os-reinstalled-a1'),
      imageRef: { name: 'ubuntu-24-04' },
    }),
    fixtureInstall('os-failed', 'os-failed-a1', ago(60), STATUS.failed(ago(40), 3, { result: 'Interrupted', cause: CAUSES.interrupted, diskEffect: INSTALLATION_DISK_EFFECT.mayHaveChanged, retry: unsafe, next: 'Reinstall' })),
    fixtureInstall('os-refused', 'os-refused-a1', ago(60), STATUS.refused(ago(59), CAUSES.imageUnavailable, { safety: 'AfterFix', reason: "This image isn't available any more. Choose another image." }, 'ChooseImage'), { imageRef: { name: 'ubuntu-22-04' } }),
    fixtureInstall('os-reinstall-failed', 'os-reinstall-failed-a1', ago(5 * DAY), STATUS.installed(ago(5 * DAY - 18), LOGIN)),
    fixtureInstall(
      'os-reinstall-failed',
      'os-reinstall-failed-a2',
      ago(60),
      STATUS.failed(ago(50), 2, { cause: CAUSES.installerNotStarted, diskEffect: INSTALLATION_DISK_EFFECT.unchanged }),
      replaces('os-reinstall-failed-a1')
    ),
    fixtureInstall('os-reinstall-lost', 'os-reinstall-lost-a1', ago(5 * DAY), STATUS.installed(ago(5 * DAY - 18), LOGIN)),
    fixtureInstall(
      'os-reinstall-lost',
      'os-reinstall-lost-a2',
      ago(60),
      STATUS.failed(ago(40), 4, { result: 'NotConfirmed', cause: CAUSES.firstBoot, diskEffect: INSTALLATION_DISK_EFFECT.written, retry: unsafe, next: 'Reinstall' }),
      replaces('os-reinstall-lost-a1')
    ),
    fixtureInstall('os-two-at-once', 'os-two-at-once-a1', ago(90), STATUS.installed(ago(70), LOGIN)),
    fixtureInstall('os-two-at-once', 'os-two-at-once-a2', ago(90), STATUS.refused(ago(70), CAUSES.overtaken, { safety: 'AfterFix', reason: 'Another install on this machine came first. Reinstall to replace what the machine runs now.' }, 'Reinstall')),
    fixtureInstall('os-server-taken-back', 'os-server-taken-back-a1', ago(60), STATUS.refused(ago(59), CAUSES.takenBack, { safety: 'Unsafe', reason: 'The provider took the server back before the install started. Create a new machine to install.' }, 'NewMachine')),
    fixtureInstall('os-reinstalling', 'os-reinstalling-a1', ago(5 * DAY), STATUS.installed(ago(5 * DAY - 18), LOGIN), { imageRef: { name: 'debian-12-20261201' } }),
    fixtureInstall('os-reinstalling', 'os-reinstalling-a2', ago(9), STATUS.installing(ago(8)), replaces('os-reinstalling-a1')),
    fixtureInstall('os-releasing', 'os-releasing-a1', ago(5 * DAY), STATUS.installed(ago(5 * DAY - 18), LOGIN)),
  ].map(acceptedEarlier);
}

const CURRENT: Record<string, string> = {
  'os-installed': 'os-installed-a1',
  'release-blocked-installed': 'release-blocked-installed-a1',
  'release-unproven-installed': 'release-unproven-installed-a1',
  'os-no-login': 'os-no-login-a1',
  'os-no-address': 'os-no-address-a1',
  'os-reinstalled': 'os-reinstalled-a2',
  'os-reinstall-failed': 'os-reinstall-failed-a1',
  'os-reinstall-lost': 'os-reinstall-lost-a1',
  'os-two-at-once': 'os-two-at-once-a1',
  'os-releasing': 'os-releasing-a1',
  'os-reinstalling': 'os-reinstalling-a1',
};

// The parts as a server's controller reports them: names padded or generic,
// and a speed only for the ports it reports one for. The drives are the
// Machine's drive summary.
const DRIVES = { small: 960197124096, large: 3840755982336 };
const drives = (...sizes: (keyof typeof DRIVES)[]): MachineDrive[] =>
  sizes.map((size, index) => ({ name: `disk-${index}`, sizeBytes: DRIVES[size], type: 'NVMe', ...(index === 0 && { boot: true }) }));
const many = (count: number, size: keyof typeof DRIVES) => Array.from({ length: count }, () => size);
const serverHardware = (): Hardware => ({
  cpu: { architecture: 'amd64', model: 'AMD EPYC 9745 128-Core Processor                ', cores: 128 },
  memory: { capacity: '1152Gi' },
  interfaces: [{ name: 'port-1', speed: '25 Gb' }, { name: 'port-2', speed: '25 Gb' }, { name: 'port-3' }, { name: 'port-4' }],
});

const NETWORK_REF = (name: string) => ({ apiGroup: 'networking.datumapis.com', kind: 'Network', namespace: 'default', name });
// The network's three attach conditions, as Fleet copies them: all True, the
// second still Unknown, or the last False.
const ATTACH: Record<'True' | 'False' | 'Unknown', Condition['status'][]> = {
  True: ['True', 'True', 'True'],
  Unknown: ['True', 'Unknown', 'Unknown'],
  False: ['True', 'True', 'False'],
};
const attach = (state: 'True' | 'False' | 'Unknown' = 'True', since = ago(6 * DAY - 1)): Condition[] =>
  (['Allocated', 'Prepared', 'Programmed'] as const).map((type, index) => ({ type, status: ATTACH[state][index], reason: 'Reported', lastTransitionTime: since }));

/** The first port on the production network with a public address, as the network writes it. */
const PRODUCTION_PORT: NetworkInterfaceStatus = {
  name: 'port-1',
  network: NETWORK_REF('production'),
  macAddress: '02:00:00:00:00:01',
  mtu: 9000,
  addresses: [
    { address: '198.51.100.24', family: 'IPv4', gateway: '198.51.100.1', primary: true },
    { address: '2001:db8::24', family: 'IPv6', gateway: '2001:db8::1' },
  ],
  externalAddresses: [{ address: '203.0.113.7', family: 'IPv4', classRef: { name: 'public' } }],
  routes: [{ destination: '0.0.0.0/0', gateway: '198.51.100.1' }, { destination: '::/0', gateway: '2001:db8::1' }],
  dns: { servers: ['198.51.100.53', '198.51.100.54'] },
  conditions: attach(),
};

/** A second port on the internal network: waiting for the network to prepare it, or failed at the switch. */
const internalPort = (state: 'False' | 'Unknown'): NetworkInterfaceStatus => ({
  name: 'port-2',
  network: NETWORK_REF('internal'),
  macAddress: '02:00:00:00:00:02',
  conditions: attach(state, ago(2)),
});

/** A bound Machine for each state of the slot, then servers with other drives and machines without a server. */
export function installMachines(spec: RawMachine['spec'], bound: NonNullable<RawMachine['status']>): RawMachine[] {
  const machine = (name: string, extra: Partial<RawMachine['metadata']> = {}, status: Partial<typeof bound> = {}): RawMachine => ({
    metadata: { name, namespace: 'default', uid: `uid-${name}`, creationTimestamp: ago(6 * DAY), finalizers: [MACHINE_FINALIZER], ...extra },
    spec: { ...spec, powerState: 'On' },
    status: {
      ...bound,
      conditions: (bound.conditions ?? []).map((c) => ({ ...c, lastTransitionTime: ago(6 * DAY - 1) })),
      allocatedHardware: { observedAt: ago(4), hardware: serverHardware() },
      storage: { drives: drives('small', 'small', ...many(4, 'large')) },
      power: { state: 'On', observedAt: ago(1) },
      network: { interfaces: [PRODUCTION_PORT] },
      ...(CURRENT[name] && { currentInstallationRef: { name: CURRENT[name] } }),
      ...status,
    },
  });
  const withConditions = (...changed: Condition[]) => ({
    conditions: (bound.conditions ?? []).map((c) => ({ lastTransitionTime: ago(6 * DAY - 1), ...(changed.find(({ type }) => type === c.type) ?? c) })),
  });
  const withDrives = (...sizes: (keyof typeof DRIVES)[]) => ({
    allocatedHardware: { observedAt: ago(4), hardware: serverHardware() },
    storage: { drives: drives(...sizes) },
  });
  const withoutServer = (reason: string) => ({
    ...withConditions({ type: 'Bound', status: 'False', reason }, { type: 'Ready', status: 'False', reason }),
    allocatedHardware: undefined,
    storage: undefined,
    power: undefined,
    network: undefined,
  });
  return [
    machine('os-none'),
    machine('os-starting'),
    machine('os-stalled'),
    machine('os-waiting'),
    machine('os-queued'),
    machine('os-installed'),
    machine('os-no-login'),
    machine('os-no-address'),
    machine('os-reinstalled'),
    machine('os-failed'),
    machine('os-refused'),
    machine('os-reinstall-failed'),
    machine('os-reinstall-lost'),
    machine('os-two-at-once'),
    machine('os-reinstalling'),
    {
      // Handed over as it is, off, with no power state asked for.
      ...machine('os-allocation-only', {}, { ...withConditions({ type: 'Ready', status: 'False', reason: 'AllocationOnly' }), power: { state: 'Off', observedAt: ago(2) } }),
      spec,
    },
    machine('os-existing-system', {}, withConditions({ type: 'Ready', status: 'True', reason: 'Adopted' })),
    machine('os-taken-back', {}, withConditions(
      { type: 'Bound', status: 'False', reason: 'ReclaimedByProvider' },
      { type: 'Ready', status: 'False', reason: 'ReclaimedByProvider' }
    )),
    machine('os-server-taken-back', {}, withoutServer('RecoveredByStaff')),
    machine('os-releasing', { deletionTimestamp: ago(3) }, {
      ...withConditions({ type: 'Ready', status: 'False', reason: 'Releasing' }),
      release: { erase: { step: 'Erasing' } },
      storage: {
        drives: drives('small', 'small', 'large', 'large').map((drive, index) => ({
          ...drive,
          erase: index === 0 ? { state: 'Erased', startedAt: ago(2), erasedAt: ago(1) } : index === 1 ? { state: 'Erasing', percent: 42, startedAt: ago(2) } : { state: 'Pending' },
        })),
      },
    }),
    // The wipe's result proved the erase: the step is gone and every drive reads Erased.
    machine('release-erased', { deletionTimestamp: ago(40) }, {
      ...withConditions({ type: 'Ready', status: 'False', reason: 'Releasing' }),
      storage: {
        drives: drives('small', 'small', 'large', 'large').map((drive, index) => ({ ...drive, erase: { state: 'Erased', startedAt: ago(30), erasedAt: ago(10 - index) } })),
      },
    }),
    // Network: a second port the network still prepares, and one it failed to attach.
    machine('network-waiting', {}, { network: { interfaces: [PRODUCTION_PORT, internalPort('Unknown')] } }),
    machine('network-failing', {}, { network: { interfaces: [PRODUCTION_PORT, internalPort('False')] } }),
    // Power: a reading older than ten minutes, a setting on its way, and one that is slow.
    machine('power-stale', {}, { power: { state: 'Off', observedAt: ago(3 * 60) } }),
    { ...machine('power-pending', {}, { power: { state: 'On', observedAt: ago(0.5), pendingSince: ago(1) } }), spec: { ...spec, powerState: 'Off' } },
    {
      ...machine('power-slow', {}, {
        power: { state: 'On', observedAt: ago(0.5), pendingSince: ago(14) },
        conditions: [
          ...(bound.conditions ?? []).map((c) => ({ ...c, lastTransitionTime: ago(6 * DAY - 1) })),
          { type: 'PowerRequestFulfilled', status: 'False', reason: 'Retrying', message: 'The server did not turn off in time. Datum tries again.', lastTransitionTime: ago(4) },
        ],
      }),
      spec: { ...spec, powerState: 'Off' },
    },
    machine('drives-0', {}, withDrives()),
    machine('drives-1', {}, withDrives('large')),
    machine('drives-12', {}, withDrives(...many(12, 'large'))),
    machine('drives-24', {}, withDrives(...many(24, 'large'))),
    machine('custody-lost', {}, withoutServer('CustodyLost')),
    machine('custody-lost-releasing', { deletionTimestamp: ago(3) }, withoutServer('CustodyLost')),
    machine('awaiting-delivery', {}, withoutServer('AwaitingDelivery')),
    machine('release-running', { deletionTimestamp: ago(3) }, withConditions({ type: 'Ready', status: 'False', reason: 'Releasing' })),
    machine('release-blocked', { deletionTimestamp: ago(3) }, withConditions({ type: 'Ready', status: 'False', reason: 'ReleaseBlocked' })),
    machine('release-blocked-installed', { deletionTimestamp: ago(3) }, withConditions({ type: 'Ready', status: 'False', reason: 'ReleaseBlocked' })),
    machine('release-blocked-lost', { deletionTimestamp: ago(3) }, {
      ...withoutServer('CustodyLost'),
      ...withConditions({ type: 'Bound', status: 'False', reason: 'CustodyLost' }, { type: 'Ready', status: 'False', reason: 'ReleaseBlocked' }),
    }),
    machine('release-unproven', { deletionTimestamp: ago(3) }, withConditions({ type: 'Ready', status: 'False', reason: 'ReleaseUnproven' })),
    machine('release-unproven-installed', { deletionTimestamp: ago(3) }, withConditions({ type: 'Ready', status: 'False', reason: 'ReleaseUnproven' })),
    machine('rejected', {}, {
      allocatedHardware: undefined,
      storage: undefined,
      power: undefined,
      network: undefined,
      conditions: [{ type: 'Accepted', status: 'False', reason: 'QuotaDenied', lastTransitionTime: ago(6 * DAY - 1) }],
    }),
  ];
}

// How long a fixture install stays in each stage. Long enough to press Cancel.
const WAITING_MS = 10_000;
const INSTALLING_MS = 15_000;

/** The installs of fixture mode, kept in memory until the page reloads. */
export function installStore({
  hasServer,
  onInstalled,
}: {
  hasServer: (machine: string) => boolean;
  onInstalled: (machine: string, installation: string) => void;
}) {
  let installs: Installation[] | undefined;
  const all = () => (installs ??= fixtureInstallList());
  let made = 0;

  const advance = (name: string, status: () => Status, delay: number, then?: () => void) =>
    setTimeout(() => {
      const index = all().findIndex((i) => i.metadata.name === name);
      if (index === -1) return;
      const install = all()[index];
      all()[index] = {
        ...install,
        metadata: { ...install.metadata, resourceVersion: `${Number(install.metadata.resourceVersion) + 1}` },
        status: { ...install.status, ...status() },
      };
      then?.();
    }, delay);

  return {
    list: (): Installation[] => [...all()],
    create: ({ metadata, spec }: NewInstallation): void => {
      const name = `${metadata.generateName}f${++made}`;
      const machine = spec.machineRef.name;
      const now = new Date().toISOString();
      const bound = hasServer(machine);
      all().push(fixtureInstall(machine, name, now, STATUS.waiting(bound ? 'AddressUnavailable' : 'Delayed', now), spec));
      if (!bound) return;
      advance(name, () => STATUS.installing(new Date().toISOString()), WAITING_MS, () =>
        advance(name, () => STATUS.installed(new Date().toISOString(), loginFor(spec.imageRef.name)), INSTALLING_MS, () => onInstalled(machine, name))
      );
    },
    cancel: (name: string, resourceVersion: string | undefined): void => {
      const index = all().findIndex((i) => i.metadata.name === name);
      if (index === -1) throw new ApiError(404, `installations "${name}" not found`);
      if (all()[index].metadata.resourceVersion !== resourceVersion) throw new ApiError(409, 'the object has been modified');
      all().splice(index, 1);
    },
  };
}

// ---- The OS status Fleet's projector would write ----

const ACTIVE = new Set(['Pending', 'Installing']);

/** An earlier build of Debian 12, which the catalog no longer lists but a Machine still runs. */
const EARLIER_IMAGES: MachineImage[] = [image('debian-12-20261201', 'debian', '12', true, 'debian', '2026-12-01')];

function osImage(name: string): MachineOSImage {
  const resolved = [...FIXTURE_IMAGES, ...EARLIER_IMAGES].find((i) => i.metadata.name === name)?.status?.resolved;
  return { name, displayName: resolved?.displayName, buildDate: resolved?.buildDate };
}

/**
 * Machine status.operatingSystem from the fixture installs, as Fleet's OS
 * projector writes it: absent without a server, Erasing while released,
 * the install that waits or runs, the last success, and the newest attempt
 * since that ended without success.
 */
export function fixtureOperatingSystem(machine: RawMachine, installs: Installation[]): MachineOperatingSystem | undefined {
  const status = machine.status;
  if (!status?.allocatedHardware) return undefined;
  // A server taken back, refused or lost has no OS status, nor one held only as an allocation.
  const lost = serverGone({ conditions: status.conditions ?? [] });
  if (machine.metadata.deletionTimestamp) return status.release?.erase || !lost ? { state: 'Erasing' } : undefined;
  if (lost || status.conditions?.some((c) => c.type === 'Ready' && c.reason === ALLOCATION_ONLY_REASON)) return undefined;
  const mine = installs.filter((i) => i.status?.machineUID === machine.metadata.uid);
  const ref = (i: Installation) => ({ installationRef: { name: i.metadata.name }, image: osImage(i.spec.imageRef.name) });
  const named = mine.find((i) => i.metadata.name === status.currentInstallationRef?.name);
  const current = named && { ...ref(named), installedAt: named.status?.completedAt };
  const active = mine.find((i) => ACTIVE.has(i.status?.phase ?? 'Pending'));
  const since = (i: Installation) => !named || Date.parse(i.status?.completedAt ?? '') > Date.parse(named.status?.completedAt ?? '');
  // Every attempt since the current install that ended without success.
  const attempts = mine.filter((i) => i.status?.phase === 'Failed' && since(i));
  const failure = attempts
    .filter((i) => i.status?.outcome && i.status.outcome.result !== 'Cancelled')
    .sort((a, b) => Date.parse(b.status?.completedAt ?? '') - Date.parse(a.status?.completedAt ?? ''))[0];
  const lastFailure = failure && { ...ref(failure), outcome: failure.status?.outcome?.result ?? 'Failed', endedAt: failure.status?.completedAt };
  if (active) {
    // Waiting until Fleet admits an operation for it; Installing from then on, steps or not.
    const waits = (active.status?.phase ?? 'Pending') === 'Pending';
    return { state: waits ? 'Waiting' : current ? 'Reinstalling' : 'Installing', current, attempt: ref(active), lastFailure };
  }
  // Any of them may have changed the disk, and one without an outcome may have.
  const effect = (i: Installation) => i.status?.outcome?.diskEffect;
  if (attempts.some((i) => effect(i) !== 'NothingSent' && effect(i) !== 'Unchanged')) return { state: 'Unknown', lastFailure };
  if (current) return { state: 'Installed', current, lastFailure };
  return { state: isExistingSystem({ conditions: status.conditions ?? [] }) ? 'ExistingSystem' : 'NotInstalled', lastFailure };
}
