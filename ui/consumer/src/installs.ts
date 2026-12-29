// What a Machine's Operating system slot shows, worked out from the project's
// Installations. Installations outlive their Machine and names get reused, so
// everything here starts from the ones that belong to this Machine.

import { findCondition } from '../../shared/conditions';
import {
  BOOTSTRAP_NOCLOUD,
  INSTALLATION_DISK_EFFECT,
  type ExpectedPredecessor,
  type Installation,
  type MachineImage,
} from '../../shared/installation-api';
import {
  ALLOCATION_ONLY_REASON,
  INSTALL_FAILURE_ADVICE,
  INSTALL_FAILURE_DEFAULT,
  INSTALL_FAILURE_WORDS,
  INSTALL_WAIT_DEFAULT,
  INSTALL_WAIT_WORDS,
  INSTALL_WORDS,
  RELEASE_BLOCKED_REASON,
  RELEASE_REASONS,
  SERVER_TAKEN_BACK_REASON,
  reclaimedCondition,
} from '../../shared/wording';
import { INSTALLS_OFFERED } from './install-switch';
import { isExistingSystem, serverGone, type Machine, type MachineDetail } from './types';

export interface Login {
  user: string;
  /** Absent when Fleet couldn't confirm it. */
  address?: string;
}

/** An Installation without its messages, which are never shown. */
export interface Install {
  name: string;
  uid?: string;
  resourceVersion?: string;
  machineName: string;
  machineUID?: string;
  /** The MachineImage's name. */
  image: string;
  keys: string[];
  /** The Installation this one asked to replace. */
  replaces?: string;
  phase: 'waiting' | 'installing' | 'installed' | 'failed';
  /** A server job exists, so deleting the Installation no longer stops it. */
  hasJob: boolean;
  /** Fleet admitted it, and its site has reported no step. It may be running, so it counts as installing. */
  startUnknown: boolean;
  deleting: boolean;
  reason?: string;
  /** The ended install's cause, in Fleet's customer words. */
  cause?: string;
  createdAt?: string;
  /** When Fleet created the server job. */
  startedAt?: string;
  endedAt?: string;
  /** False only when this install is known to have left the disk alone. */
  touchedDisk: boolean;
  lastRunUID?: string;
  login?: Login;
}

// The cause that ends the second of two installs asked for at about the same
// time. Fleet refuses it before it runs.
const SECOND_REASONS = new Set(['OvertakenByInstall']);

// The waiting reasons of an install Fleet has not started. WaitingForSite is
// admitted, and may be running.
const WAITING_REASONS = new Set(['PredecessorInstalling', 'ServerBusy', 'ServerCheck', 'SiteUnavailable', 'AddressUnavailable', 'Delayed']);

const LINUX_USER = /^[a-z_][a-z0-9_-]{0,31}$/;
const IPV4 = /^(?:(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(?:\.(?!$)|$)){4}$/;

function isAddress(value: string): boolean {
  if (IPV4.test(value)) return true;
  return /^[0-9a-f:.]+$/i.test(value) && value.includes(':') && URL.canParse(`http://[${value}]/`);
}

// Project members can write Installation status (fleet#465), and the page
// offers these as a command to run, so only a plain user name and an IP
// address literal count as a login. A bad address drops the user too.
function toLogin(login: { user?: unknown; address?: unknown } | undefined): Login | undefined {
  const { user, address } = login ?? {};
  if (typeof user !== 'string' || !LINUX_USER.test(user)) return undefined;
  if (address === undefined || address === '') return { user };
  return typeof address === 'string' && isAddress(address) ? { user, address } : undefined;
}

export function toInstall(raw: Installation): Install {
  const status = raw.status ?? {};
  const conditions = status.conditions ?? [];
  const accepted = findCondition(conditions, 'Accepted');
  const ready = findCondition(conditions, 'Ready');
  const reason = ready?.reason ?? accepted?.reason;
  const phase: Install['phase'] =
    status.phase === 'Ready' || status.phase === 'Replaced'
      ? 'installed'
      : status.phase === 'Failed'
        ? 'failed'
        : status.phase === 'Installing' && !WAITING_REASONS.has(reason ?? '')
          ? 'installing'
          : 'waiting';
  const refused = accepted?.status === 'False' || SECOND_REASONS.has(reason ?? '');
  const ended = phase === 'installed' || phase === 'failed';
  return {
    name: raw.metadata.name,
    uid: raw.metadata.uid,
    resourceVersion: raw.metadata.resourceVersion,
    machineName: raw.spec.machineRef.name,
    machineUID: status.machineUID || undefined,
    image: raw.spec.imageRef.name,
    keys: raw.spec.sshAuthorizedKeys ?? [],
    replaces: raw.spec.expectedPredecessor?.type === 'Installation' ? raw.spec.expectedPredecessor.name : undefined,
    phase,
    // A phase this page does not know may have a job.
    hasJob: !!status.resolvedImage || (!!status.phase && status.phase !== 'Pending'),
    startUnknown: phase === 'installing' && ready?.reason === 'WaitingForSite',
    deleting: !!raw.metadata.deletionTimestamp,
    reason,
    cause: status.outcome?.cause?.message,
    createdAt: raw.metadata.creationTimestamp,
    startedAt: accepted?.status === 'True' ? accepted.lastTransitionTime : undefined,
    // A refusal has no completedAt.
    endedAt: ended ? (status.completedAt ?? accepted?.lastTransitionTime ?? raw.metadata.creationTimestamp) : undefined,
    // Without a value, only a refusal proves the disk was left alone. A resolved
    // image means a server job existed, and InstallationConflict that one Fleet
    // did not expect does.
    touchedDisk:
      status.outcome?.diskEffect !== INSTALLATION_DISK_EFFECT.nothingSent &&
      status.outcome?.diskEffect !== INSTALLATION_DISK_EFFECT.unchanged &&
      !(refused && !status.outcome && !status.resolvedImage && reason !== 'InstallationConflict'),
    lastRunUID: status.lastRunUID,
    login: phase === 'installed' ? toLogin(status.login) : undefined,
  };
}

export const at = (time: string | undefined) => (time ? Date.parse(time) || 0 : 0);
const isActive = (install: Install) => install.phase === 'waiting' || install.phase === 'installing';
export const isSecond = (install: Install) => install.phase === 'failed' && SECOND_REASONS.has(install.reason ?? '');
/** The server was taken back before the install ran. Its Machine never gets another. */
export const isTakenBack = (install: Install) => install.phase === 'failed' && install.reason === SERVER_TAKEN_BACK_REASON;

/** Whether an install is for this Machine, not another or an earlier one of its name. */
export function belongsTo(machine: Pick<Machine, 'name' | 'uid' | 'createdAt'>, install: Install): boolean {
  if (install.machineUID) return install.machineUID === machine.uid;
  return (
    install.machineName === machine.name &&
    !!install.createdAt &&
    !!machine.createdAt &&
    at(install.createdAt) >= at(machine.createdAt)
  );
}

export type OsState =
  /** Nothing was ever installed, as far as the records say. */
  | { kind: 'none' }
  | { kind: 'no-server' }
  /** An install was asked for, and the server was taken back before it ran. */
  | { kind: 'taken-back'; install: Install }
  /** Only refused seconds are left, and what ran before them may have changed the disk. */
  | { kind: 'disk-changed' }
  | { kind: 'waiting' | 'installing'; install: Install }
  /** `install` is absent when its record is gone or is another Machine's. */
  | {
      kind: 'installed';
      install?: Install;
      /** Something since may have changed the disk, so this system may be gone. */
      touched?: boolean;
    }
  | {
      kind: 'failed';
      install: Install;
      /** An earlier install had succeeded. */
      reinstall: boolean;
      /** Any install since the last success may have changed the disk. */
      touched: boolean;
      /** The last success, when nothing since may have touched the disk. */
      previous?: Install;
    };

export interface OsView {
  state: OsState;
  /** Another install asked for at about the same time, which waits or was refused. */
  second?: 'waiting' | 'refused';
  /** The Machine does not name the finished install yet, so its predecessor is not known. */
  settling: boolean;
}

type OsMachine = Pick<MachineDetail, 'name' | 'uid' | 'createdAt' | 'conditions' | 'currentInstallation' | 'deletingSince'>;

/** A Machine that never gets a server, or lost the one it had. */
const hasNoFuture = (machine: Pick<MachineDetail, 'conditions'>) =>
  !!reclaimedCondition(machine.conditions) || findCondition(machine.conditions, 'Accepted')?.status === 'False';

export const isAllocationOnly = (machine: Pick<MachineDetail, 'conditions'>) =>
  findCondition(machine.conditions, 'Ready')?.reason === ALLOCATION_ONLY_REASON;

/**
 * Fleet says that it releases the server, or that the release is blocked or
 * not confirmed. The reason replaces AllocationOnly and the ones that mark an
 * existing system, so nothing may then be said of a disk without an install.
 */
export const isReleaseReported = (machine: Pick<MachineDetail, 'conditions'>) =>
  RELEASE_REASONS.has(findCondition(machine.conditions, 'Ready')?.reason ?? '');

/** The release cannot go on without staff, so the customer is told to ask. */
export const isReleaseBlocked = (machine: Pick<MachineDetail, 'conditions'>) =>
  findCondition(machine.conditions, 'Ready')?.reason === RELEASE_BLOCKED_REASON;

export const isBound = (machine: Pick<MachineDetail, 'conditions'>) => findCondition(machine.conditions, 'Bound')?.status === 'True';

/**
 * Whether an install can run on this Machine.
 * Nothing says before the binding that the server runs an existing workload,
 * so none is offered until then.
 */
export const canInstall = (machine: Pick<MachineDetail, 'conditions' | 'deletingSince'>) =>
  !machine.deletingSince &&
  isBound(machine) &&
  !serverGone(machine) &&
  !isAllocationOnly(machine) &&
  !isReleaseReported(machine) &&
  !isExistingSystem(machine);

export function osView(machine: OsMachine, installs: Install[]): OsView {
  const mine = installs.filter((install) => belongsTo(machine, install));

  // Fleet can refuse the second while the first still runs, so it may end before the first does.
  const refusedSince = (install: Install) => mine.some((other) => isSecond(other) && at(other.createdAt) >= at(install.createdAt));

  // The one that runs comes first, then one with a job, then the oldest.
  const rank = (install: Install) => (install.phase === 'installing' ? 0 : install.hasJob ? 1 : 2);
  const active = mine.filter(isActive).sort((a, b) => rank(a) - rank(b) || at(a.createdAt) - at(b.createdAt));
  if (active.length > 0) {
    const [install] = active;
    return {
      state: { kind: install.phase === 'installing' ? 'installing' : 'waiting', install },
      second: active.length > 1 ? 'waiting' : refusedSince(install) ? 'refused' : undefined,
      settling: false,
    };
  }

  // The install can say so before the Machine does. It is final for both, so
  // nothing is offered and no earlier install or login shows.
  const [takenBack] = mine.filter(isTakenBack).sort((a, b) => at(b.createdAt) - at(a.createdAt));
  if (takenBack) return { state: { kind: 'taken-back', install: takenBack }, settling: false };

  // The server is gone, and may be someone else's now: its login must not show.
  // A Machine being released keeps its last state, unless its server was lost or taken back.
  if (serverGone(machine) || (!isBound(machine) && !machine.deletingSince)) return { state: { kind: 'no-server' }, settling: false };

  // Oldest first. The refused second ends after the one that ran, so it comes last on a tie.
  const ended = mine
    .filter((install) => !isActive(install))
    .sort((a, b) => at(a.endedAt) - at(b.endedAt) || Number(isSecond(a)) - Number(isSecond(b)) || at(a.createdAt) - at(b.createdAt));
  const second = ended.length > 0 && refusedSince(ended[ended.length - 1]) ? 'refused' : undefined;

  const named = machine.currentInstallation;
  const succeeded = ended.filter((install) => install.phase === 'installed');
  const newest = succeeded[succeeded.length - 1];
  const recorded = succeeded.find((install) => install.name === named);
  // Fleet names the install on the Machine first, but the page reads the two
  // apart, so a newer success may not be named yet.
  const current = !named || (recorded && at(newest.endedAt) > at(recorded.endedAt)) ? newest : recorded;
  const settling = !!current && current.name !== named;

  const since = ended.filter((install) => {
    if (install.phase !== 'failed') return false;
    if (current) return at(install.createdAt) >= at(current.createdAt) || at(install.endedAt) > at(current.endedAt);
    // Without the last success's record there is no time to compare with.
    return !named || install.replaces === named;
  });
  // lastRunUID can name an install that ran and whose record was deleted since.
  const known = new Set(mine.map((install) => install.uid));
  const failures = since.filter((install) => !isSecond(install));
  const touched = since.some(
    ({ touchedDisk, lastRunUID }) => touchedDisk || (!!lastRunUID && lastRunUID !== 'None' && !known.has(lastRunUID)),
  );
  if (failures.length > 0) {
    return {
      state: {
        kind: 'failed',
        install: failures[failures.length - 1],
        reinstall: !!current || !!named,
        touched,
        previous: touched ? undefined : current,
      },
      second,
      settling,
    };
  }
  if (current || named) {
    return {
      state: { kind: 'installed', install: current && { ...current, login: touched ? undefined : current.login }, touched: touched || undefined },
      second,
      settling,
    };
  }
  return { state: { kind: touched ? 'disk-changed' : isBound(machine) ? 'none' : 'no-server' }, second, settling };
}

/** The one install the page offers now, if any. */
export function installAction(machine: MachineDetail, { state, settling }: OsView): 'install' | 'reinstall' | 'retry' | undefined {
  if (!INSTALLS_OFFERED || settling || !canInstall(machine)) return undefined;
  switch (state.kind) {
    case 'none':
    case 'disk-changed':
      return 'install';
    case 'installed':
      return 'reinstall';
    case 'failed':
      return 'retry';
    default:
      return undefined;
  }
}

/** An operating system Fleet installed is on the disk, as far as the records say. */
export const hasSystem = ({ state }: OsView) =>
  (state.kind === 'installed' && !state.touched) || (state.kind === 'failed' && state.reinstall && !state.touched);

/** The login the page may show. */
export const loginOf = ({ state }: OsView): Login | undefined =>
  state.kind === 'installed' ? state.install?.login : state.kind === 'failed' ? state.previous?.login : undefined;

/** Whether the page should read again soon: an install waits, runs or just finished. */
export function installsChanging(machine: OsMachine, installs: Install[]): boolean {
  if (hasNoFuture(machine)) return false;
  const { state, settling } = osView(machine, installs);
  return settling || state.kind === 'waiting' || state.kind === 'installing';
}

/** Whether a server job of this Machine has not ended, so a release has to wait for it. */
export const hasRunningJob = (machine: Pick<Machine, 'name' | 'uid' | 'createdAt'>, installs: Install[]) =>
  installs.some((install) => isActive(install) && install.hasJob && belongsTo(machine, install));

/**
 * Whether Cancel is offered: only while no server job shows. Fleet creates the
 * job just before it writes status, so a cancel can still come too late.
 */
export const canCancel = (install: Install) =>
  install.phase === 'waiting' && !install.hasJob && !install.deleting && !!install.uid && !!install.resourceVersion;

export const waitReason = (install: Install) => INSTALL_WAIT_WORDS[install.reason ?? ''] ?? INSTALL_WAIT_DEFAULT;

// These reasons' words say that nothing was installed, which can't be said of an
// install that may have changed the disk.
const NOTHING_INSTALLED_REASONS = new Set(['SSHLoginUnavailable', SERVER_TAKEN_BACK_REASON]);
export const saysNothingInstalled = ({ reason = '', touchedDisk }: Install) => NOTHING_INSTALLED_REASONS.has(reason) && !touchedDisk;
function failureCause({ reason = '', cause, touchedDisk }: Install): string {
  if (touchedDisk && reason === SERVER_TAKEN_BACK_REASON) return INSTALL_WORDS.takenBackUnrecorded;
  if (touchedDisk && NOTHING_INSTALLED_REASONS.has(reason)) return INSTALL_FAILURE_DEFAULT;
  return cause ?? INSTALL_FAILURE_WORDS[reason] ?? INSTALL_FAILURE_DEFAULT;
}

/** Why an install failed, and what to do about it while the page offers installs, or where else to do it. */
export function failureReason(install: Install): string {
  const elsewhere = install.reason === 'WorkloadNotAcknowledged';
  const advice = INSTALLS_OFFERED || elsewhere ? INSTALL_FAILURE_ADVICE[install.reason ?? ''] : undefined;
  return [failureCause(install), advice].filter(Boolean).join(' ');
}

/** What a new install replaces, as the page shows it now. Fleet refuses it if that changed. */
export const predecessorOf = (machine: Pick<MachineDetail, 'currentInstallation'>): ExpectedPredecessor =>
  machine.currentInstallation ? { type: 'Installation', name: machine.currentInstallation } : { type: 'None' };

// ---- Images ----

export interface OsImage {
  name: string;
  /** Such as "Debian 12"; the image's own name until its definition is known. */
  label: string;
  /** Published now, and able to take SSH keys. Fleet refuses any other. */
  offered: boolean;
}

const familyName = (family: string) =>
  family
    .split('-')
    .map((word) => word.charAt(0).toUpperCase() + word.slice(1))
    .join(' ');

export function toImage(raw: MachineImage): OsImage {
  const definition = raw.status?.resolved;
  return {
    name: raw.metadata.name,
    label: definition ? `${familyName(definition.family)} ${definition.version}` : raw.metadata.name,
    offered:
      !raw.metadata.deletionTimestamp &&
      findCondition(raw.status?.conditions ?? [], 'Available')?.status === 'True' &&
      !!definition?.bootstrapFormats?.includes(BOOTSTRAP_NOCLOUD) &&
      // Fleet's own rule for the user, which refuses any other.
      LINUX_USER.test(definition.loginUser ?? ''),
  };
}

export const imageLabel = (name: string, images: OsImage[] | undefined) =>
  images?.find((image) => image.name === name)?.label ?? name;
