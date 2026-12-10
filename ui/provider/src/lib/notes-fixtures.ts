// Synthetic notes for the fixture preview and tests (slice P5, D18). Created
// notes stay in memory for the page load, with the author the API would set.

import { FIXTURE_NAMES } from './inventory-fixtures';
import type { AssetNote } from './notes';

const ANCHOR = Date.now();
const at = (minutesAgo: number) => new Date(ANCHOR - minutesAgo * 60_000).toISOString();

const note = (name: string, device: string, minutesAgo: number, kind: AssetNote['spec']['kind'], text: string, url?: string): AssetNote => ({
  metadata: { name, namespace: 'default', creationTimestamp: at(minutesAgo) },
  spec: { targetRef: { apiGroup: 'fleet.datumapis.com', kind: 'Device', name: device }, kind, text, ...(url && { links: [{ url }] }) },
  status: { author: { username: 'tech@example.com' } },
});

const created: AssetNote[] = [];
const NOTES: AssetNote[] = [
  note('note-psu', FIXTURE_NAMES.server, 120, 'Warning', 'PSU 2 fan noisy; replacement ordered, ticket 1234', 'https://example.com/tickets/1234'),
  note('note-racked', FIXTURE_NAMES.server, 7 * 24 * 60, 'Success', 'Racked and cabled; as-built photo linked', 'https://example.com/photos/a01-01'),
];

export const fixtureNotes = (device: string) => [...created, ...NOTES].filter((item) => item.spec.targetRef.name === device);

export function fixtureCreateNote(input: AssetNote): AssetNote {
  const saved: AssetNote = { ...input, metadata: { ...input.metadata, name: `${input.metadata.generateName ?? 'note-'}${created.length + 1}`, creationTimestamp: new Date().toISOString() }, status: { author: { username: 'staff@example.com' } } };
  created.unshift(saved);
  return saved;
}
