// A Machine's Installations, as the page reads them. The Machine's own
// status.operatingSystem says what is on the disk and which install waits,
// runs or last failed (ui/shared/machine-status.ts reads it); this file finds
// those Installations, and what the page may offer next.

import { findCondition } from '../../shared/conditions';
import { BOOTSTRAP_NOCLOUD, type ExpectedPredecessor, type Installation, type MachineImage } from '../../shared/installation-api';
import { buildWords, readInstallationOutcome, type DriveView, type OsImageView, type OsStatusView } from '../../shared/machine-status';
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
const isActive = (install: Install) => install.phase !== 'ended';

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

/** An install of this Machine that has not ended, which a new one would queue behind. */
export const unfinishedInstall = (machine: Pick<Machine, 'name' | 'uid' | 'createdAt'>, installs: Install[] | undefined) =>
  installs?.find((install) => isActive(install) && belongsTo(machine, install));

/**
 * The one install the page offers now, if any, with the checks the command
 * line makes before it sends one. Nothing while another install of the
 * Machine has not ended, and no first install while an earlier one reads
 * Ready without being the current one. Try again only when the failed
 * install's outcome says a retry is safe and the OS is not unknown; otherwise
 * a failure is replaced by a reinstall, or a first install.
 */
export function installAction(machine: MachineDetail, installs: Install[] | undefined): 'install' | 'reinstall' | 'retry' | undefined {
  const os = machine.os;
  if (!os || !canInstall(machine) || unfinishedInstall(machine, installs)) return undefined;
  if (os.state === 'Waiting' || os.state === 'Installing' || os.state === 'Reinstalling' || os.state === 'Erasing') return undefined;
  if (!machine.currentInstallation && installs?.some((install) => install.raw.status?.phase === 'Ready' && belongsTo(machine, install))) return undefined;
  // OS unknown: some attempt since the last success may have changed the disk,
  // not only the newest one, so only a reinstall replaces what is there.
  if (os.state === 'Unknown') return 'reinstall';
  const failed = namedInstall(machine, installs, os.lastFailure?.installation);
  if (failed && readInstallationOutcome(failed.raw)?.retry?.safe) return 'retry';
  return os.state === 'NotInstalled' ? 'install' : 'reinstall';
}

/**
 * What an install would do to the disk, as the dialog says it: a first
 * install writes the boot disk; a reinstall replaces what the OS status says
 * is there; with the OS unknown, whatever is there. An installed OS is replaced
 * even when Fleet can't name the install that put it there.
 */
export interface InstallPlan {
  mode: 'first' | 'replace' | 'unknown';
  /** The image a reinstall replaces. */
  replaces?: OsImageView;
  /** The drive an install writes, when the Machine reports it. */
  boot?: DriveView;
  /** The server has drives besides the boot disk. */
  otherDrives: boolean;
  /** Power is set to Off, so the install powers the server on and off again. */
  powersOn: boolean;
}

export function installPlan(machine: MachineDetail): InstallPlan {
  const os = machine.os;
  const mode = os?.state === 'Unknown' ? 'unknown' : machine.currentInstallation || os?.state === 'Installed' ? 'replace' : 'first';
  return {
    mode,
    replaces: mode === 'replace' ? os?.current?.image : undefined,
    boot: machine.drives.find((drive) => drive.boot),
    otherDrives: machine.drives.length > 1,
    powersOn: machine.powerIntent === 'Off',
  };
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

/** What a new install replaces, as the page shows it now. Fleet refuses it if that changed. */
export const predecessorOf = (machine: Pick<MachineDetail, 'currentInstallation'>): ExpectedPredecessor =>
  machine.currentInstallation ? { type: 'Installation', name: machine.currentInstallation } : { type: 'None' };

const predecessorName = (p: ExpectedPredecessor | undefined) => (p?.type === 'Installation' ? p.name : '');

/** Whether two predecessors name the same thing. */
export const samePredecessor = (a: ExpectedPredecessor | undefined, b: ExpectedPredecessor | undefined) =>
  a?.type === b?.type && predecessorName(a) === predecessorName(b);

// ---- Images ----

export interface OsImage {
  name: string;
  /** Such as "Debian 12": the catalog's display name, or the image's own name without one. */
  label: string;
  /** Such as "15 Dec build"; absent for an image published without a build date. */
  build?: string;
  /** Published and resolved now. The command line refuses any other. */
  offered: boolean;
  /** Takes SSH keys for a login user. An image that takes none gets no keys. */
  takesKeys: boolean;
}

// The command line's availability check: resolved, and Available True.
export function toImage(raw: MachineImage): OsImage {
  const definition = raw.status?.resolved;
  return {
    name: raw.metadata.name,
    label: definition?.displayName || raw.metadata.name,
    build: buildWords(definition?.buildDate),
    offered: !raw.metadata.deletionTimestamp && !!definition && findCondition(raw.status?.conditions ?? [], 'Available')?.status === 'True',
    // Fleet's own rule for SSH keys, which refuses keys for any other.
    takesKeys: !!definition?.bootstrapFormats?.includes(BOOTSTRAP_NOCLOUD) && LINUX_USER.test(definition.loginUser ?? ''),
  };
}
