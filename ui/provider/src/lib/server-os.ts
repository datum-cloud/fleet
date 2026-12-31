// The server's OS, for the Lifecycle card's OS row. The only source is the
// boot disk record on the server's summary (ServerStatus
// status.operatingSystem), which custody's coordinator writes in the same
// write that records the end of an install or a wipe. It covers a free
// server, one staff hold and one a customer holds alike, so no customer
// Machine is read. The newest successful DeviceInstallation is never read as
// what is on the disk. A summary that is missing, unreadable or out of date
// reads Unknown, never its last word.

import { buildWords } from '../../../shared/machine-status';
import { DISK_OS_REASON_WORDS, OPERATION_BANNER_WORDS, OS_STATE_WORDS, SERVER_PAGE } from '../../../shared/wording';
import { pastWaiting } from './operation-banner';
import type { OperationRecord, RecordPhase } from './operations';
import type { MissingSummary, RawDiskOperatingSystem, RawServerStatus } from './server-status';

const W = SERVER_PAGE.cards.os;
const RUNNING = OPERATION_BANNER_WORDS.kinds;

/** What the OS row reads: the installed image, or words with a reason in the tooltip. */
export type OsRow =
  | { kind: 'installed'; label?: string; build?: string; installedAt?: string; name: string }
  | { kind: 'text'; text: string; tip?: string }
  | { kind: 'loading' };

/** Why a disk is Unknown, in one staff sentence. */
export const diskReasonTip = (reason: string | undefined) => (reason && DISK_OS_REASON_WORDS.reasons[reason]) || DISK_OS_REASON_WORDS.other;

/** The kinds whose run may change the boot disk, as the summary's operation names them. */
const WIPES = new Set(['DeviceWipe', 'DeviceDiskWipe']);

export interface OsRowInput {
  /** The server's summary, when one was read. */
  summary?: RawServerStatus;
  /** Whether that summary is current (serverState's `current`). */
  current: boolean;
  /** Why there is no summary, when there is none. */
  missing: MissingSummary;
  /** The install the summary names as running, as the operations list read it: its label, exact image, phase and step. */
  install?: Pick<OperationRecord, 'image' | 'imageLabel' | 'phase' | 'progress'>;
}

/**
 * The row. Nothing while the summary loads; Unknown when it cannot be read or
 * is not current; the banner's Installing or Reinstalling once the install the
 * summary names is past waiting, as the banner reads it, and Wiping while it
 * names a wipe; else the boot disk record.
 */
export function osRow({ summary, current, missing, install }: OsRowInput): OsRow {
  if (!summary) {
    if (missing === 'pending') return { kind: 'loading' };
    return { kind: 'text', text: W.unknown, tip: missing === 'unreadable' ? W.unreadable : W.notCurrent };
  }
  if (!current) return { kind: 'text', text: W.unknown, tip: W.notCurrent };
  // A summary from before the record reads as nothing recorded.
  const os: RawDiskOperatingSystem = summary.status?.operatingSystem ?? { state: 'Unknown', reason: 'NotRecorded' };
  const operation = summary.status?.operation;
  // The record keeps its last value while an operation runs: the disk may be changing.
  // Before that the banner reads waiting, and the row keeps the record's value. The list's
  // record is read more often than the summary; without one, the summary's phase decides.
  if (operation?.kind === 'DeviceInstallation' && pastWaiting(install ?? { phase: operation.phase as RecordPhase | undefined })) {
    const verb = os.state === 'Installed' || os.state === 'ExistingSystem' ? RUNNING.DeviceInstallation.rerun : RUNNING.DeviceInstallation.running;
    return { kind: 'text', text: install?.imageLabel ? `${verb} ${install.imageLabel}` : verb, ...(install?.image && { tip: install.image }) };
  }
  if (operation && WIPES.has(operation.kind)) return { kind: 'text', text: RUNNING.DeviceWipe.running };
  switch (os.state) {
    case 'Installed':
      if (!os.image?.name) return { kind: 'text', text: W.unknown, tip: diskReasonTip('ImageNotRecorded') };
      return {
        kind: 'installed',
        name: os.image.name,
        ...(os.image.displayName && { label: os.image.displayName }),
        ...(os.image.displayName && buildWords(os.image.buildDate) && { build: buildWords(os.image.buildDate) }),
        ...(os.installedAt && { installedAt: os.installedAt }),
      };
    case 'NotInstalled':
      return { kind: 'text', text: OS_STATE_WORDS.NotInstalled.staff };
    case 'ExistingSystem':
      return { kind: 'text', text: OS_STATE_WORDS.ExistingSystem.staff, tip: W.existing };
    default:
      // Unknown, and any state this page does not know.
      if (os.state === 'Unknown' && os.reason === 'NotRecorded') return { kind: 'text', text: W.notRecorded, tip: diskReasonTip('NotRecorded') };
      return { kind: 'text', text: W.unknown, tip: diskReasonTip(os.state === 'Unknown' ? os.reason : undefined) };
  }
}
