// A server's stage, health, reasons, next step and holder, as Fleet's server
// status projector writes them (ServerStatus, fleet.datumapis.com/v1alpha1,
// internal/serverstatus; docs/development/server-status.md). The UI reads the
// verdict and only formats it: no page derives a server's state from its
// conditions any more.

import { useEffect, useState } from 'react';
import { useQuery, type UseQueryResult } from '@tanstack/react-query';
import type { List, ObjectMeta } from '../../../shared/fleet-api';
import { HEALTH_WORDS, STAGES, type HealthKey, type StageKey } from '../../../shared/wording';
import { ApiError, PLUGIN_ID, PROVIDER_PROJECT, listAllProvider } from './api';
import type { CapacityTone, ConsumerRef, PlannedStateView } from './capacity-state';
import { useInventoryRead } from './inventory-read';

const USE_FIXTURES = import.meta.env.VITE_FLEET_FIXTURES === 'true';
const INVENTORY_API = '/apis/fleet.datumapis.com/v1alpha1';
const REFETCH_INTERVAL_MS = 10_000;

/** The nine lifecycle stages, as the API names them. */
export type ServerStage = 'Planned' | 'Received' | 'Racked' | 'Reachable' | 'Qualified' | 'Offered' | 'InUse' | 'Releasing' | 'Retired';
export type ServerHealth = 'OK' | 'NeedsAction' | 'Unknown';
export type ServerHolderType = 'None' | 'Customer' | 'Release' | 'Service' | 'Retired';

/** A ServerStatus as written. */
export interface RawServerStatus {
  apiVersion?: string;
  kind?: string;
  metadata: ObjectMeta;
  status?: {
    displayName?: string;
    deviceRef?: { name: string; uid?: string };
    machineCapacityRef?: { name: string };
    stage: ServerStage;
    stageSince?: string;
    health: ServerHealth;
    reasons?: { reason: string; message?: string }[];
    summary?: string;
    next?: string;
    forSale?: boolean;
    heldBy: {
      type: ServerHolderType;
      summary?: string;
      consumerRef?: ConsumerRef;
      project?: string;
      machine?: { namespace: string; name: string };
      allocationPhase?: string;
    };
    reservedFor?: ConsumerRef;
    reservationSource?: string;
    operation?: { kind: string; name: string; phase?: string; admittedAt?: string; deadline?: string };
    /** What is on the boot disk, copied from custody. Absent only without a Device. */
    operatingSystem?: RawDiskOperatingSystem;
    placement?: { facility?: string; rack?: string; position?: number };
    model?: string;
    serial?: string;
    location?: string;
    pool?: string;
    /** The digest a plan pins to run the burn-in image the server's site serves. */
    burnInImageDigest?: string;
    computedAt: string;
  };
}

export type RawServerStatusList = List<RawServerStatus>;

/** A boot disk's state, as custody's coordinator records it. */
export type DiskOsState = 'NotInstalled' | 'Installed' | 'ExistingSystem' | 'Unknown';

/**
 * What is on a server's boot disk (status.operatingSystem). Reason is set only
 * for Unknown. The record's driveSerials and drivesUnread are left out: they
 * decide when the coordinator ends a record, and no page shows them.
 */
export interface RawDiskOperatingSystem {
  state: DiskOsState;
  image?: { name: string; displayName?: string; buildDate?: string };
  installedAt?: string;
  operation?: { kind: string; name: string; fence: number };
  reason?: string;
  since?: string;
  adoption?: { allocation: string };
}

// Stage and health words come from the shared wording table, which names
// them by its own keys; the API names stages and health in CamelCase.
const STAGE_KEY: Record<ServerStage, StageKey> = {
  Planned: 'planned',
  Received: 'received',
  Racked: 'racked',
  Reachable: 'reachable',
  Qualified: 'qualified',
  Offered: 'offered',
  InUse: 'in-use',
  Releasing: 'releasing',
  Retired: 'retired',
};
const HEALTH_KEY: Record<ServerHealth, HealthKey> = { OK: 'ok', NeedsAction: 'needs-action', Unknown: 'unknown' };

const stageWord = (stage: ServerStage) => STAGES.find((words) => words.key === STAGE_KEY[stage])!.staff;

/** The staff word of each stage, by its API name. */
export const STAGE_LABEL = Object.fromEntries(Object.keys(STAGE_KEY).map((stage) => [stage, stageWord(stage as ServerStage)])) as Record<ServerStage, string>;

/** The stages in lifecycle order, the wording table's order. */
export const STAGE_ORDER: ServerStage[] = STAGES.map((words) => (Object.keys(STAGE_KEY) as ServerStage[]).find((stage) => STAGE_KEY[stage] === words.key)!);

/** The staff word of each health, by its API name. */
export const HEALTH_LABEL = Object.fromEntries(Object.entries(HEALTH_KEY).map(([health, key]) => [health, HEALTH_WORDS[key].staff])) as Record<ServerHealth, string>;

/** Health in the order a person scans for it: problems first. */
export const HEALTH_ORDER: ServerHealth[] = ['NeedsAction', 'Unknown', 'OK'];

// Unknown is grey, like every other Unknown on the staff pages: not knowing a
// server's state is not a warning about the server.
const HEALTH_TONE: Record<ServerHealth, CapacityTone> = { OK: 'neutral', NeedsAction: 'attention', Unknown: 'neutral' };

// Green only for a server anyone can buy now; one in use, reserved or
// waiting stays grey, as a customer's server is never a warning.
const toneOf = (summary: NonNullable<RawServerStatus['status']>): CapacityTone =>
  summary.health === 'OK' && summary.stage === 'Offered' && !summary.reservedFor ? 'positive' : HEALTH_TONE[summary.health] ?? 'attention';

/**
 * How old a summary may be before it reads Unknown. The projector rewrites an
 * unchanged summary once a minute (refreshAfter in projector.go); twice that
 * leaves room for a slow pass without showing a stopped projector's last word.
 * Age is the viewer's clock less computedAt, so it assumes the browser's clock
 * is within about a minute of the API server's: a clock far ahead reads every
 * server Unknown, one far behind hides a stopped projector for longer.
 */
export const SUMMARY_MAX_AGE_MS = 2 * 60_000;

/** How often a page re-reads the clock, so a summary turns Unknown when it ages even if no read changes it. */
export const SUMMARY_CLOCK_MS = 15_000;

/**
 * The time the page judges summaries against. It ticks on its own: a stopped
 * projector leaves the polled data unchanged, so nothing else would re-render
 * the page when its summaries pass SUMMARY_MAX_AGE_MS.
 */
export function useSummaryClock(): number {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const timer = setInterval(() => setNow(Date.now()), SUMMARY_CLOCK_MS);
    return () => clearInterval(timer);
  }, []);
  return now;
}

/** A server's summary as the pages show it. */
export interface ServerStateView {
  /** The stage, when a summary was read. */
  stage?: ServerStage;
  stageLabel: string;
  health: ServerHealth;
  /** The health word: the badge text. */
  label: string;
  tone: CapacityTone;
  /** One plain sentence: why the server is in its stage and health. */
  reason: string;
  /** What staff do next, when there is something to do. */
  next?: string;
  /** The reason codes as Fleet wrote them, most important first: secondary detail. */
  raw: string[];
  /** Who holds the server, from the summary, and in a few words. */
  heldBy?: ServerHolderType;
  heldBySummary?: string;
  /** The phase of the allocation that binds the server, when one does. */
  allocationPhase?: string;
  /** An operation custody records as running. */
  operation?: string;
  /** The state stands, but something about it needs a look: a second server is recorded at the slot. */
  warning?: boolean;
  /** Its kind, as custody names it (DevicePowerOperation, …). */
  operationKind?: string;
  /**
   * The first reason code Fleet wrote, or SummaryMissing and SummaryStale
   * when no current summary was read: the Servers list's Reason facet.
   */
  reasonCode?: string;
  /** Fleet is taking the server back, also when reasonCode names a problem. */
  reclaiming?: boolean;
  /** The server runs a workload Fleet did not install, also when reasonCode names a problem. */
  externalWorkload?: boolean;
  /** The BMC fault whose reset is the next step. */
  resetBMC?: string;
  /** The BMC fault whose reset has to wait, or needs a check first, as Fleet may be working on the server. */
  waitBMC?: string;
  /** When the summary was computed. */
  computedAt?: string;
  /** Fleet's summary was read and is fresh. False when it is missing, unreadable or stale: nothing here then says the server is idle. */
  current: boolean;
}

/**
 * The words one badge shows for a server: its stage, with its health when
 * that is not OK ("Qualified · Needs action"); the health alone without a
 * summary. Filters, sorting and menu reasons use the same words.
 */
export function serverBadgeLabel(state: Pick<ServerStateView, 'stage' | 'stageLabel' | 'health' | 'label'>): string {
  if (!state.stage) return state.label;
  return state.health === 'OK' ? state.stageLabel : `${state.stageLabel} · ${state.label}`;
}

/** Why a server has no summary to show. */
export type MissingSummary = 'pending' | 'unreadable' | 'none';

const MISSING: Record<MissingSummary, string> = {
  pending: 'Fleet’s server summary has not been read yet.',
  unreadable: 'Fleet’s server summaries could not be read.',
  none: 'Fleet has not written a summary for this server yet.',
};

const ageWords = (ms: number) => {
  const minutes = Math.round(ms / 60_000);
  if (minutes < 60) return `${minutes} min`;
  const hours = Math.round(minutes / 60);
  return hours < 48 ? `${hours} h` : `${Math.round(hours / 24)} days`;
};

const escape = (text: string) => text.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');

/**
 * The summary in the page's words. Project names in the sentence read by
 * their labels, as the summary carries resource names only. A summary older
 * than SUMMARY_MAX_AGE_MS keeps its stage but reads Unknown: the projector
 * may have stopped, so its last word is never shown as the server's state.
 */
export function serverState(
  status: RawServerStatus | undefined,
  { missing = 'none', projectLabel, now = Date.now() }: { missing?: MissingSummary; projectLabel?: (project: string) => string; now?: number } = {}
): ServerStateView {
  const summary = status?.status;
  if (!summary) return { stageLabel: '—', health: 'Unknown', label: HEALTH_LABEL.Unknown, tone: HEALTH_TONE.Unknown, reason: MISSING[missing], raw: [], reasonCode: 'SummaryMissing', current: false };
  let reason = summary.summary || `${STAGE_LABEL[summary.stage] ?? summary.stage}.`;
  if (projectLabel) {
    const projects = [summary.heldBy.project, summary.reservedFor?.kind === 'Project' ? summary.reservedFor.name : undefined].filter((p): p is string => !!p);
    for (const project of new Set(projects)) {
      const label = projectLabel(project);
      if (label !== project) reason = reason.replace(new RegExp(`\\b${escape(project)}\\b`, 'g'), label);
    }
  }
  const raw = (summary.reasons ?? []).map((r) => (r.message ? `${r.reason}: ${r.message}` : r.reason));
  const resetBMC = summary.next && summary.reasons?.find((r) => BMC_FAULT_STEPS[r.reason] === summary.next)?.reason;
  const waitBMC = BMC_WAIT_STEP.test(summary.next ?? '') && summary.reasons?.find((r) => r.reason in BMC_FAULT_STEPS)?.reason;
  const view: ServerStateView = {
    stage: summary.stage,
    stageLabel: STAGE_LABEL[summary.stage] ?? summary.stage,
    health: summary.health,
    label: HEALTH_LABEL[summary.health] ?? summary.health,
    tone: toneOf(summary),
    reason,
    ...(summary.next && { next: summary.next }),
    raw,
    heldBy: summary.heldBy.type,
    ...(summary.heldBy.summary && { heldBySummary: projectLabel && summary.heldBy.project ? summary.heldBy.summary.replace(summary.heldBy.project, projectLabel(summary.heldBy.project)) : summary.heldBy.summary }),
    ...(summary.heldBy.allocationPhase && { allocationPhase: summary.heldBy.allocationPhase }),
    ...(summary.operation && { operation: `${summary.operation.kind} ${summary.operation.name}`, operationKind: summary.operation.kind }),
    ...(reasonCodeOf(summary) && { reasonCode: reasonCodeOf(summary) }),
    ...(summary.reasons?.some((r) => r.reason === 'Reclaiming') && { reclaiming: true }),
    ...(summary.reasons?.some((r) => r.reason === 'ExternalWorkload') && { externalWorkload: true }),
    ...(resetBMC && { resetBMC }),
    ...(waitBMC && { waitBMC }),
    computedAt: summary.computedAt,
    current: true,
  };
  const age = now - Date.parse(summary.computedAt);
  if (!(age <= SUMMARY_MAX_AGE_MS)) {
    return {
      ...view,
      health: 'Unknown',
      label: HEALTH_LABEL.Unknown,
      tone: HEALTH_TONE.Unknown,
      reason: Number.isFinite(age) ? `Fleet last summarised this server ${ageWords(age)} ago, so its state now is not known.` : 'Fleet’s summary of this server has no computed time.',
      next: undefined,
      resetBMC: undefined,
      waitBMC: undefined,
      raw: [`Last summary: ${reason}`, ...raw],
      reasonCode: 'SummaryStale',
      current: false,
    };
  }
  return view;
}

// Reasons that name what holds the server or where it stands, not a problem. A held
// server with a problem lists its state first and the problem after it (withProblem
// in internal/serverstatus/verdict.go); the problem is the reason worth filtering by.
const STATE_REASONS = new Set(['Available', 'Reserved', 'InUse', 'Allocating', 'Releasing', 'Reclaiming', 'InService', 'Retired', 'OperationRunning', 'Held', 'AllocationDisabled', 'CapacityDeleting', 'NotRegistered', 'Adopted', 'ExternalWorkload', 'Recovering', 'WaitingForDrive']);

/**
 * The faults of a server's BMC and the next step each gives: Go's bmcFaults. The
 * Go test TestThePortalKnowsEveryBMCFault fails when they differ.
 */
export const BMC_FAULT_STEPS: Record<string, string> = {
  BMCSystemUnanswered: 'Reset the BMC',
  BMCRedfishStuck: 'Reset the BMC out of band, for example with an IPMI cold reset',
};
/**
 * The step of such a fault while Fleet may be working on the server, or has a
 * wipe queued behind the fault: Go's waitStep and checkStep, held to them by the
 * same test.
 */
export const BMC_WAIT_STEP = /^(Wait until .+ has ended|Check that no wipe or erase still runs on the BMC), then reset the BMC/;

/**
 * The reason codes of a release that has stopped, so its server stays held:
 * Go's stops, its word for a cause it does not know, a project that is no
 * customer, after which nothing goes on with the release, and a staff recovery
 * that failed or was deleted. The Go test
 * TestThePortalKnowsEveryStoppedRelease fails when they differ.
 */
export const STOPPED_RELEASE_REASONS = new Set(['WipeFailed', 'WipeUnproven', 'NoWipeMethod', 'NoDriveToWipe', 'DriveMissing', 'DriveUncovered', 'CleaningStopped', 'CustodyLost', 'DeviceRecreated', 'ReleaseUnproven', 'NotACustomer', 'RecoveryFailed']);

/** Whether a current summary says that the release of the server has stopped. */
export const releaseStopped = (state?: Pick<ServerStateView, 'current' | 'reasonCode'>): boolean => !!state?.current && STOPPED_RELEASE_REASONS.has(state.reasonCode ?? '');

/**
 * The next steps that ask staff to create a recovery now. One that names
 * something to do first (wait for an operation, set a policy, move a drive)
 * does not match, as Fleet would refuse the recovery before that. The Go test
 * TestThePortalKnowsEveryRecoveryStep fails when they differ.
 */
export const RECOVERY_STEP = /^(Create a DeviceReleaseRecovery to wipe and release it|Read why recovery .+ failed, then create a new one$|Make the project a customer again, or create a DeviceReleaseRecovery)/;

/**
 * Whether a current summary says that nobody uses the server, its release does
 * not go on, and a recovery is the next step. A server that a Machine still
 * holds is not Releasing, so it is never offered here. Fleet decides the
 * recovery itself from live reads.
 */
export const recoveryIsNext = (state?: Pick<ServerStateView, 'current' | 'stage' | 'next'>): boolean =>
  !!state?.current && state.stage === 'Releasing' && RECOVERY_STEP.test(state.next ?? '');

/** The reason code the Servers list files a server under: its first problem when it has one, else its first reason. */
function reasonCodeOf(summary: NonNullable<RawServerStatus['status']>): string | undefined {
  const reasons = summary.reasons ?? [];
  // While staff recover a server, the reasons after that one are being dealt with, except a fault of its BMC.
  if (reasons[0]?.reason === 'Recovering') return (reasons.find((r) => r.reason in BMC_FAULT_STEPS) ?? reasons[0]).reason;
  if (summary.health !== 'OK') return (reasons.find((r) => !STATE_REASONS.has(r.reason)) ?? reasons[0])?.reason;
  return reasons[0]?.reason;
}

/** Summaries by the sale record and by the Device they name. */
export interface ServerStatusIndex {
  byCapacity: Map<string, RawServerStatus>;
  byDevice: Map<string, RawServerStatus>;
}

const key = (namespace: string | undefined, name: string) => `${namespace ?? ''}/${name}`;

export function indexServerStatuses(statuses: RawServerStatus[] | undefined): ServerStatusIndex {
  const byCapacity = new Map<string, RawServerStatus>();
  const byDevice = new Map<string, RawServerStatus>();
  for (const status of statuses ?? []) {
    const namespace = status.metadata.namespace;
    if (status.status?.machineCapacityRef?.name) byCapacity.set(key(namespace, status.status.machineCapacityRef.name), status);
    // A summary is named after its Device, in the Device's namespace.
    byDevice.set(key(namespace, status.status?.deviceRef?.name ?? status.metadata.name), status);
  }
  return { byCapacity, byDevice };
}

export const summaryForCapacity = (index: ServerStatusIndex, capacity: { namespace?: string; name: string }) => index.byCapacity.get(key(capacity.namespace, capacity.name));
export const summaryForDevice = (index: ServerStatusIndex, device: { metadata: { namespace?: string; name: string } }) => index.byDevice.get(key(device.metadata.namespace, device.metadata.name));

/** Every summary in the provider project, across namespaces. */
export async function fetchServerStatuses(): Promise<RawServerStatus[]> {
  if (USE_FIXTURES) {
    const scale = await import('./fleet-scale-fixture');
    if (scale.fleetScaleSelected()) return scale.fleetScaleServerStatuses();
    return (await import('./server-status-fixtures')).fixtureServerStatuses();
  }
  return listAllProvider<RawServerStatus>(`${INVENTORY_API}/serverstatuses`);
}

export const SERVER_STATUS_QUERY_KEY = [PLUGIN_ID, 'serverstatuses', PROVIDER_PROJECT] as const;

/** The summaries, polled as the capacity list is. A denied or failed read is reported, never thrown. */
export function useServerStatuses(enabled = true): UseQueryResult<RawServerStatus[], ApiError> {
  const read = useInventoryRead(fetchServerStatuses);
  return useQuery<RawServerStatus[], ApiError>({ queryKey: SERVER_STATUS_QUERY_KEY, queryFn: read, enabled, refetchInterval: REFETCH_INTERVAL_MS, retry: false });
}

/** Why a summary is missing, from the read's own state. */
export function missingFrom(read: Pick<UseQueryResult<unknown, unknown>, 'data' | 'error'>): MissingSummary {
  return read.error ? 'unreadable' : read.data ? 'none' : 'pending';
}

/**
 * The state a row of a planned slot shows. A planned slot has no Device and
 * no ServerStatus: its badge is the slot's own state (plannedState), in the
 * Planned stage, and no health to read. Its Delivered condition is Fleet's
 * own word on it, so it counts as current: a planned server can be deleted.
 */
export function plannedRowState(view: PlannedStateView): ServerStateView {
  return { stageLabel: STAGE_LABEL.Planned, health: 'Unknown', label: view.label, tone: view.tone, reason: view.reason, ...(view.next && { next: view.next }), raw: view.raw ? [view.raw] : [], current: true };
}

/**
 * A second server recorded at an attached server's slot: the state stands,
 * with Fleet's message from the capacity's Delivered condition after its
 * reason, and a warning mark. Every view that shows a server's state passes
 * it through here, so the Servers page, the Machines pages and the Device
 * pages read the contested slot alike.
 */
export function withContestedSlot(state: ServerStateView, delivered?: { reason?: string; message?: string }): ServerStateView {
  if (delivered?.reason !== 'SlotContested') return state;
  return { ...state, reason: [state.reason, delivered.message].filter(Boolean).join(' '), warning: true };
}
