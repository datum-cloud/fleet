// The server's OS, for the Lifecycle card's OS row and the banner's image.
// The only source is the customer Machine that holds the server: its
// status.operatingSystem, which the OS projector writes. Staff have no OS
// record of their own yet, and the newest successful DeviceInstallation is
// never read as what is on the disk: an install that ended in doubt, or a
// wipe after it, would turn uncertainty into readiness. Without a readable
// Machine the row reads Unknown.

import { skipToken, useQuery } from '@tanstack/react-query';
import type { Machine } from '../../../shared/fleet-api';
import { readOsStatus, type OsStatusView } from '../../../shared/machine-status';
import { SERVER_PAGE } from '../../../shared/wording';
import { PLUGIN_ID, USE_FIXTURES, proxyFetch } from './api';

const METAL_API = '/apis/metal.datumapis.com/v1alpha1';
const W = SERVER_PAGE.cards.os;

/** The Machine the sale record says holds the server, by project, namespace and name. */
export interface HeldMachine { project?: string; namespace?: string; name: string }

async function fetchMachine(machine: Required<Pick<HeldMachine, 'project'>> & HeldMachine): Promise<Machine | null> {
  const namespace = machine.namespace ?? 'default';
  if (USE_FIXTURES) return (await import('./machine-fixtures')).fixtureProjectMachines(machine.project).find((item) => item.metadata.name === machine.name && (item.metadata.namespace ?? 'default') === namespace) ?? null;
  return proxyFetch<Machine>(machine.project, `${METAL_API}/namespaces/${encodeURIComponent(namespace)}/machines/${encodeURIComponent(machine.name)}`);
}

/** The read's key: one Machine, by project, namespace and name. */
export const heldMachineKey = (machine: HeldMachine | undefined) => [PLUGIN_ID, 'held-machine', machine?.project ?? '', machine?.namespace ?? 'default', machine?.name ?? ''] as const;

/** The holding Machine's OS: loading, unreadable (any failed read), absent (no Machine, or no OS status on it) or ok. */
export type HeldOsRead =
  | { status: 'loading' }
  | { status: 'unreadable' }
  | { status: 'absent' }
  | { status: 'ok'; os: OsStatusView };

/** The holding Machine's OS status in staff words. A failed read never shows the data from before it. */
export function useHeldMachineOs(machine: HeldMachine | undefined): HeldOsRead {
  const project = machine?.project;
  const enabled = !!(project && machine);
  const read = useQuery({
    queryKey: heldMachineKey(machine),
    queryFn: enabled ? () => fetchMachine({ ...machine!, project: project! }) : skipToken,
    refetchInterval: 30_000,
    retry: false,
  });
  if (!enabled) return { status: 'absent' };
  if (read.isError) return { status: 'unreadable' };
  if (read.data === undefined) return { status: 'loading' };
  const os = read.data ? readOsStatus(read.data.status?.operatingSystem, 'staff') : undefined;
  return os ? { status: 'ok', os } : { status: 'absent' };
}

/** What the OS row reads: the installed image, or words with a reason in the tooltip. */
export type OsRow =
  | { kind: 'installed'; label: string; build?: string; installedAt?: string; name?: string }
  | { kind: 'text'; text: string; tip?: string }
  | { kind: 'loading' };

/** The row for a read: nothing while it loads, Unknown with why when it fails or finds no OS. */
export function osRowOf(read: HeldOsRead): OsRow {
  if (read.status === 'loading') return { kind: 'loading' };
  if (read.status === 'unreadable') return { kind: 'text', text: W.unknown, tip: W.unreadable };
  return osRow(read.status === 'ok' ? read.os : undefined);
}

/**
 * The row: the installed image, its build and when; the attempt's image while
 * an install replaces one; Not installed yet before the first one finishes;
 * Unknown, with why, once an outcome may have changed the disk or when no
 * Machine's OS can be read.
 */
export function osRow(os: OsStatusView | undefined): OsRow {
  if (!os) return { kind: 'text', text: W.unknown, tip: W.notRecorded };
  if (os.state === 'Unknown') return { kind: 'text', text: W.unknown, tip: W.mayHaveChanged(os.lastFailure?.resultLabel) };
  const installing = os.state === 'Installing' || os.state === 'Reinstalling';
  // The first install: the banner says what runs, the row what is on the disk.
  if (os.state === 'NotInstalled' || ((installing || os.state === 'Waiting') && !os.current)) return { kind: 'text', text: W.notYet };
  if (installing) return { kind: 'text', text: os.attempt?.image ? `${os.label} ${os.attempt.image.label}` : os.label };
  if (os.current && (os.state === 'Installed' || os.state === 'Waiting')) {
    const image = os.current.image;
    return { kind: 'installed', label: image?.label ?? os.label, ...(image?.build && { build: image.build }), ...(os.current.installedAt && { installedAt: os.current.installedAt }), ...(image?.name && { name: image.name }) };
  }
  return { kind: 'text', text: os.label };
}
