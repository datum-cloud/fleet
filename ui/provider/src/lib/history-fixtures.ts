// Synthetic activity for the fixture preview and tests (slice P5), worded as
// Fleet's ActivityPolicies word them (docs/development/activity-policies.md):
// a bulk Take off sale across four servers and a bulk power cycle, each with
// a reason and its request ID, and what Fleet itself recorded.

import { FIXTURE_NAMES } from './inventory-fixtures';
import type { RawActivity } from './history';

const ANCHOR = Date.now();
const MIN = 60_000;
const at = (minutesAgo: number) => new Date(ANCHOR - minutesAgo * MIN).toISOString();

export const FIXTURE_TAKE_OFF_REQUEST = 'r-7f3c0001';
export const FIXTURE_POWER_REQUEST = 'r-5a210002';
const STAFF = 'staff@example.com';

const person = (id: string, minutesAgo: number, kind: string, resource: string, summary: string): RawActivity =>
  ({ metadata: { name: id, creationTimestamp: at(minutesAgo) }, spec: { summary, changeSource: 'human', actor: { type: 'user', name: STAFF }, resource: { apiGroup: 'fleet.datumapis.com', kind, name: resource } } });
const fleet = (id: string, minutesAgo: number, kind: string, resource: string, summary: string, actor = 'fleet-custody-coordinator@fleet.datumapis.com'): RawActivity =>
  ({ metadata: { name: id, creationTimestamp: at(minutesAgo) }, spec: { summary, changeSource: 'system', actor: { type: 'system', name: actor }, resource: { apiGroup: 'fleet.datumapis.com', kind, name: resource } } });

const BULK_SERVERS = [FIXTURE_NAMES.server, 'example-srv-a01-02', 'example-srv-a01-03', 'example-srv-a01-04'];

function entriesFor(server: string): RawActivity[] {
  const own = [
    fleet(`act-${server}-alloc`, 3 * 24 * 60, 'MachineAllocation', `${server}-alloc`, `Fleet allocated server ${server} to machine example-web-1 in project example-project`, 'control@fleet.datumapis.com'),
    fleet(`act-${server}-qualified`, 6 * 24 * 60, 'DeviceCommissioning', `${server}-commission-1`, `Qualification of server ${server} passed`),
    fleet(`act-${server}-install`, 3 * 24 * 60 - 30, 'DeviceInstallation', `${server}-install-1`, `Install run on server ${server} succeeded`),
  ];
  if (!BULK_SERVERS.includes(server)) return own;
  return [
    person(`act-${server}-offsale`, 95, 'MachineCapacity', `device-synthetic-${server}`, `${STAFF} took server ${server} off sale: PDU swap in rack A01, change CHG-0077 (request ${FIXTURE_TAKE_OFF_REQUEST})`),
    ...(server === FIXTURE_NAMES.server ? [
      // The note's own activity; the tab shows the listed note instead (notes-fixtures.ts).
      { ...person(`act-${server}-noted`, 120, 'AssetNote', '', `tech@example.com added a ticket to device ${server}`), spec: { summary: `tech@example.com added a ticket to device ${server}`, changeSource: 'human', actor: { type: 'user', name: 'tech@example.com' }, resource: { apiGroup: 'fleet.datumapis.com', kind: 'AssetNote', name: '' }, links: [{ marker: 'a ticket', resource: { kind: 'AssetNote', name: 'note-psu' } }] } },
      person(`act-${server}-cycle`, 24 * 60 + 40, 'DevicePowerOperation', `${server}-power-c1`, `${STAFF} asked to power-cycle server ${server}: customer reported a hang, support 5521 (request ${FIXTURE_POWER_REQUEST})`),
      fleet(`act-${server}-cycled`, 24 * 60 + 39, 'DevicePowerOperation', `${server}-power-c1`, `Power cycle of server ${server} succeeded`),
    ] : []),
    ...own,
  ];
}

// Every fixture entry links its server's Device by UID, as the policies' Device links do (spec.relatedUIDs).
const ALL = [...new Set([...BULK_SERVERS, FIXTURE_NAMES.registrableServer])]
  .flatMap((server) => entriesFor(server).map((entry) => ({ ...entry, spec: { ...entry.spec, relatedUIDs: [`synthetic-${server}`] } })));

/** The fixture answer to an ActivityQuery: a server's entries, or one request's across servers, newest first, in pages of 50. */
export function fixtureActivityQuery(filter: string, cursor?: string): { items: RawActivity[]; next?: string } {
  // Every fixture entry is within the newest 30 days: an older window is empty.
  if (cursor === 'end') return { items: [] };
  const request = /\(request (r-[0-9a-f]{8})\)/.exec(filter)?.[1];
  // Evaluate serverFilter's clauses: the UID in relatedUIDs, or the Device or its sale settings as the resource.
  const uid = /^'([^']+)' in spec\.relatedUIDs/.exec(filter)?.[1];
  const device = /spec\.resource\.kind == 'Device' && spec\.resource\.name == '([^']+)'/.exec(filter)?.[1];
  const forServer = (entry: RawActivity) => (!!uid && !!entry.spec.relatedUIDs?.includes(uid))
    || (entry.spec.resource?.kind === 'Device' && entry.spec.resource.name === device)
    || (!!uid && entry.spec.resource?.kind === 'MachineCapacity' && entry.spec.resource.name === `device-${uid}`);
  const matching = ALL
    .filter((entry) => request ? entry.spec.summary.includes(`(request ${request})`) : forServer(entry))
    .sort((a, b) => (b.metadata.creationTimestamp ?? '').localeCompare(a.metadata.creationTimestamp ?? ''));
  const start = cursor ? Number(cursor) : 0;
  const page = matching.slice(start, start + 50);
  return { items: page, ...(start + 50 < matching.length && { next: String(start + 50) }) };
}
