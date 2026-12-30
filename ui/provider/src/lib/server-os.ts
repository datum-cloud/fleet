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

/** The holding Machine's OS status in staff words, or undefined while it cannot be read. */
export function useHeldMachineOs(machine: HeldMachine | undefined): OsStatusView | undefined {
  const project = machine?.project;
  const read = useQuery({
    queryKey: heldMachineKey(machine),
    queryFn: project && machine ? () => fetchMachine({ ...machine, project }) : skipToken,
    refetchInterval: 30_000,
    retry: false,
  });
  return read.data ? readOsStatus(read.data.status?.operatingSystem, 'staff') : undefined;
}

/** What the OS row reads: the installed image, or words with a reason in the tooltip. */
export type OsRow =
  | { kind: 'installed'; label: string; build?: string; installedAt?: string; name?: string }
  | { kind: 'text'; text: string; tip?: string };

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
