// A Machine's Installations, as the page reads them. The Machine's own
// status.operatingSystem says what is on the disk and which install waits,
// runs or last failed (ui/shared/machine-status.ts reads it); this file finds
// those Installations, and what the page may offer next.

import { findCondition } from '../../shared/conditions';
import { BOOTSTRAP_NOCLOUD, type ExpectedPredecessor, type Installation, type MachineImage } from '../../shared/installation-api';
import { readInstallationOutcome, type OsStatusView } from '../../shared/machine-status';
import { ALLOCATION_ONLY_REASON, RELEASE_BLOCKED_REASON, RELEASE_REASONS } from '../../shared/wording';
import { isExistingSystem, serverGone, type Machine, type MachineDetail } from './types';

export interface Login {
  user: string;
  /** Absent when Fleet couldn't confirm it. */
  address?: string;
}

/** An Installation, with the fields the page decides on. `raw` is for the shared readers. */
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
  /** Ended means Ready, Failed or Replaced. */
  phase: 'waiting' | 'installing' | 'ended';
  /** A server job exists, so deleting the Installation no longer stops it. */
  hasJob: boolean;
  deleting: boolean;
  createdAt?: string;
  login?: Login;
  raw: Installation;
}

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

const ENDED = new Set(['Ready', 'Failed', 'Replaced']);

export function toInstall(raw: Installation): Install {
  const status = raw.status ?? {};
  const ended = ENDED.has(status.phase ?? '');
  return {
    name: raw.metadata.name,
    uid: raw.metadata.uid,
    resourceVersion: raw.metadata.resourceVersion,
    machineName: raw.spec.machineRef.name,
    machineUID: status.machineUID || undefined,
    image: raw.spec.imageRef.name,
    keys: raw.spec.sshAuthorizedKeys ?? [],
    replaces: raw.spec.expectedPredecessor?.type === 'Installation' ? raw.spec.expectedPredecessor.name : undefined,
    phase: ended ? 'ended' : status.phase === 'Installing' ? 'installing' : 'waiting',
    // A phase this page does not know may have a job.
    hasJob: !!status.resolvedImage || (!!status.phase && status.phase !== 'Pending'),
    deleting: !!raw.metadata.deletionTimestamp,
    createdAt: raw.metadata.creationTimestamp,
    login: status.phase === 'Ready' ? toLogin(status.login) : undefined,
    raw,
  };
}

export const at = (time: string | undefined) => (time ? Date.parse(time) || 0 : 0);
export const isActive = (install: Install) => install.phase !== 'ended';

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

/** The Installation the OS status names, when it is this Machine's and was read. */
export function namedInstall(machine: Pick<Machine, 'name' | 'uid' | 'createdAt'>, installs: Install[] | undefined, name: string | undefined): Install | undefined {
  return name ? installs?.find((install) => install.name === name && belongsTo(machine, install)) : undefined;
}

export const isAllocationOnly = (machine: Pick<MachineDetail, 'conditions'>) =>
  findCondition(machine.conditions, 'Ready')?.reason === ALLOCATION_ONLY_REASON;

/**
 * Fleet says that it releases the server, or that the release is blocked or
 * not confirmed.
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

/**
 * The one install the page offers now, if any: as a button once installs are
 * offered in the portal (INSTALLS_OFFERED), as a command until then. Try
 * again only when the failed install's outcome says a retry is safe and the
 * OS is not unknown; otherwise a failure is replaced by a reinstall, or a
 * first install.
 */
export function installAction(machine: MachineDetail, installs: Install[] | undefined): 'install' | 'reinstall' | 'retry' | undefined {
  const os = machine.os;
  if (!os || !canInstall(machine)) return undefined;
  if (os.state === 'Waiting' || os.state === 'Installing' || os.state === 'Reinstalling' || os.state === 'Erasing') return undefined;
  // OS unknown: some attempt since the last success may have changed the disk,
  // not only the newest one, so only a reinstall replaces what is there.
  if (os.state === 'Unknown') return 'reinstall';
  const failed = namedInstall(machine, installs, os.lastFailure?.installation);
  if (failed && readInstallationOutcome(failed.raw)?.retry?.safe) return 'retry';
  return os.state === 'NotInstalled' ? 'install' : 'reinstall';
}

const OS_MOVING = new Set<OsStatusView['state']>(['Waiting', 'Installing', 'Reinstalling', 'Erasing']);

/** Whether the page should read again soon: an install waits or runs, or the disks are being erased. */
export function installsChanging(machine: MachineDetail, installs: Install[]): boolean {
  if (machine.os && OS_MOVING.has(machine.os.state)) return true;
  return installs.some((install) => isActive(install) && belongsTo(machine, install));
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
  /** Takes SSH keys for a login user, so an install of it needs --ssh-key. */
  takesKeys: boolean;
}

const familyName = (family: string) =>
  family
    .split('-')
    .map((word) => word.charAt(0).toUpperCase() + word.slice(1))
    .join(' ');

export function toImage(raw: MachineImage): OsImage {
  const definition = raw.status?.resolved;
  const takesKeys = !!definition?.bootstrapFormats?.includes(BOOTSTRAP_NOCLOUD) && !!definition.loginUser;
  return {
    takesKeys,
    name: raw.metadata.name,
    label: definition ? definition.displayName || `${familyName(definition.family)} ${definition.version}` : raw.metadata.name,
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
