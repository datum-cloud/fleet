import { ApiError } from './api-error';
import type { Condition } from '../../../shared/conditions';
import { MACHINE_FINALIZER, type Hardware, type MachineDrive } from '../../../shared/fleet-api';
import {
  BOOTSTRAP_NOCLOUD,
  INSTALLATION_DISK_EFFECT,
  SSH_KEYS_BOOTSTRAP,
  type Installation,
  type MachineImage,
  type NewInstallation,
} from '../../../shared/installation-api';
import type { RawMachine } from '../types';

// One synthetic Machine and its Installations for each state of the Operating
// system slot. The statuses are what internal/staging/installation.go writes,
// with the login and disk fields. Addresses
// are documentation ranges (RFC 5737, RFC 3849).

/** A public key with every byte zero, so it belongs to no one. */
export const FIXTURE_KEY = `ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAI${'A'.repeat(43)} alice@example.com`;

const DIGEST = `sha256:${'0'.repeat(64)}`;
const MINUTE = 60_000;
const ago = (minutes: number) => new Date(Date.now() - minutes * MINUTE).toISOString();

const image = (name: string, family: string, version: string, available = true, loginUser: string | undefined = family): MachineImage => ({
  metadata: { name, namespace: 'default' },
  spec: { source: { publisherRef: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: 'datum-cloud' }, name } },
  status: {
    resolved: { family, version, architecture: 'amd64', firmwareModes: ['UEFI'], digest: DIGEST, bootstrapFormats: [BOOTSTRAP_NOCLOUD], ...(loginUser && { loginUser }) },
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

const MESSAGE = 'Operator text about device-example that no customer may read.';
const conditions = (accepted: Condition['status'], ready: Condition['status'], reason: string, time: string): Condition[] => [
  { type: 'Accepted', status: accepted, reason: accepted === 'True' ? 'OperationAdmitted' : reason, message: MESSAGE, lastTransitionTime: time },
  { type: 'Ready', status: ready, reason, message: MESSAGE, lastTransitionTime: time },
];

// The status Fleet writes for each stage of an install.
export const STATUS = {
  waiting: (reason: string, time: string): Status => ({ phase: 'Pending', conditions: conditions('Unknown', 'False', reason, time) }),
  queued: (time: string): Status => ({
    phase: 'Installing',
    resolvedImage: { name: 'debian-12', digest: DIGEST },
    conditions: conditions('Unknown', 'False', 'ServerBusy', time),
  }),
  admitted: (time: string): Status => ({
    phase: 'Installing',
    resolvedImage: { name: 'debian-12', digest: DIGEST },
    conditions: conditions('True', 'False', 'WaitingForSite', time),
  }),
  installing: (time: string): Status => ({
    phase: 'Installing',
    resolvedImage: { name: 'debian-12', digest: DIGEST },
    conditions: conditions('True', 'False', 'Installing', time),
  }),
  installed: (time: string, login?: Status['login']): Status => ({
    phase: 'Ready',
    resolvedImage: { name: 'debian-12', digest: DIGEST },
    completedAt: time,
    outcome: { result: 'Installed', stoppedAt: 'FirstBoot', diskEffect: INSTALLATION_DISK_EFFECT.written, retry: { safety: 'Safe' }, next: 'None' },
    login,
    conditions: conditions('True', 'True', 'FirstBootVerified', time),
  }),
  /** A job that ran and failed. */
  failed: (reason: string, time: string, disk?: string): Status => ({
    phase: 'Failed',
    resolvedImage: { name: 'debian-12', digest: DIGEST },
    completedAt: time,
    outcome: disk ? { result: 'Failed', diskEffect: disk, retry: { safety: 'Safe' }, next: 'TryAgain' } : undefined,
    conditions: conditions('True', 'False', reason, time),
  }),
  /** Refused before a job existed. Fleet writes no completedAt for it. */
  refused: (reason: string, time: string): Status => ({ phase: 'Failed', conditions: conditions('False', 'False', reason, time) }),
};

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
  return [
    fixtureInstall('train-03', 'train-03-a1', ago(13), STATUS.installing(ago(12))),
    fixtureInstall('os-waiting', 'os-waiting-a1', ago(2), STATUS.waiting('AddressUnavailable', ago(2))),
    fixtureInstall('build-runner', 'build-runner-a1', ago(25), STATUS.waiting('Delayed', ago(25))),
    fixtureInstall('os-queued', 'os-queued-a1', ago(4), STATUS.queued(ago(3))),
    fixtureInstall('os-installed', 'os-installed-a1', ago(3 * DAY), STATUS.installed(ago(3 * DAY - 18), LOGIN)),
    fixtureInstall('release-blocked-installed', 'release-blocked-installed-a1', ago(3 * DAY), STATUS.installed(ago(3 * DAY - 18), LOGIN)),
    fixtureInstall('release-unproven-installed', 'release-unproven-installed-a1', ago(3 * DAY), STATUS.installed(ago(3 * DAY - 18), LOGIN)),
    fixtureInstall('os-no-login', 'os-no-login-a1', ago(3 * DAY), STATUS.installed(ago(3 * DAY - 18))),
    fixtureInstall('os-no-address', 'os-no-address-a1', ago(3 * DAY), STATUS.installed(ago(3 * DAY - 18), { user: LOGIN.user })),
    fixtureInstall('os-reinstalled', 'os-reinstalled-a1', ago(5 * DAY), STATUS.installed(ago(5 * DAY - 18), LOGIN)),
    fixtureInstall('os-reinstalled', 'os-reinstalled-a2', ago(DAY), STATUS.installed(ago(DAY - 18), loginFor('ubuntu-24-04')), {
      ...replaces('os-reinstalled-a1'),
      imageRef: { name: 'ubuntu-24-04' },
    }),
    fixtureInstall('os-failed', 'os-failed-a1', ago(60), STATUS.failed('StepFailed', ago(40), INSTALLATION_DISK_EFFECT.mayHaveChanged)),
    fixtureInstall('os-refused', 'os-refused-a1', ago(60), STATUS.refused('ImageWithdrawn', ago(59))),
    fixtureInstall('os-reinstall-failed', 'os-reinstall-failed-a1', ago(5 * DAY), STATUS.installed(ago(5 * DAY - 18), LOGIN)),
    fixtureInstall(
      'os-reinstall-failed',
      'os-reinstall-failed-a2',
      ago(60),
      STATUS.failed('DeviceUnplaced', ago(50), INSTALLATION_DISK_EFFECT.unchanged),
      replaces('os-reinstall-failed-a1')
    ),
    fixtureInstall('os-reinstall-lost', 'os-reinstall-lost-a1', ago(5 * DAY), STATUS.installed(ago(5 * DAY - 18), LOGIN)),
    fixtureInstall(
      'os-reinstall-lost',
      'os-reinstall-lost-a2',
      ago(60),
      STATUS.failed('StepFailed', ago(40)),
      replaces('os-reinstall-lost-a1')
    ),
    fixtureInstall('os-two-at-once', 'os-two-at-once-a1', ago(90), STATUS.installed(ago(70), LOGIN)),
    fixtureInstall('os-two-at-once', 'os-two-at-once-a2', ago(90), STATUS.refused('OvertakenByInstall', ago(70))),
    fixtureInstall('os-disk-changed', 'os-disk-changed-a2', ago(60), { ...STATUS.refused('OvertakenByInstall', ago(59)), lastRunUID: 'uid-deleted' }),
    fixtureInstall('os-server-taken-back', 'os-server-taken-back-a1', ago(60), {
      ...STATUS.refused('ServerTakenBack', ago(59)),
      outcome: { result: 'NotAccepted', diskEffect: INSTALLATION_DISK_EFFECT.nothingSent, retry: { safety: 'Unsafe' }, next: 'NewMachine' },
    }),
    fixtureInstall('os-releasing', 'os-releasing-a1', ago(10), STATUS.installing(ago(9))),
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
};

// The parts as a server's controller reports them: names padded or generic,
// and no speed for a port. The drives are the Machine's drive summary.
const DRIVES = { small: 960197124096, large: 3840755982336 };
const drives = (...sizes: (keyof typeof DRIVES)[]): MachineDrive[] =>
  sizes.map((size, index) => ({ name: `disk-${index}`, sizeBytes: DRIVES[size], type: 'NVMe', ...(index === 0 && { boot: true }) }));
const many = (count: number, size: keyof typeof DRIVES) => Array.from({ length: count }, () => size);
const serverHardware = (): Hardware => ({
  cpu: { architecture: 'amd64', model: 'AMD EPYC 9745 128-Core Processor                ', cores: 128 },
  memory: { capacity: '1152Gi' },
  interfaces: ['port-1', 'port-2', 'port-3', 'port-4'].map((name) => ({ name })),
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
      power: { state: 'On' },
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
  });
  return [
    machine('os-none'),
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
    {
      // Handed over as it is, off, with no power state asked for.
      ...machine('os-allocation-only', {}, { ...withConditions({ type: 'Ready', status: 'False', reason: 'AllocationOnly' }), power: { state: 'Off' } }),
      spec,
    },
    machine('os-existing-system', {}, withConditions({ type: 'Ready', status: 'True', reason: 'Adopted' })),
    machine('os-disk-changed'),
    machine('os-taken-back', {}, withConditions(
      { type: 'Bound', status: 'False', reason: 'ReclaimedByProvider' },
      { type: 'Ready', status: 'False', reason: 'ReclaimedByProvider' }
    )),
    machine('os-server-taken-back', {}, withoutServer('RecoveredByStaff')),
    machine('os-releasing', { deletionTimestamp: ago(3) }),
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
