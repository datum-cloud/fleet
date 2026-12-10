// Synthetic notes for the fixture preview and tests (slice P5, D18). Created
// notes stay in memory for the page load, with the author the API would set.
// Shaped as fleet#534's AssetNote.

import { FIXTURE_NAMES } from './inventory-fixtures';
import type { AssetNote } from './notes';

const ANCHOR = Date.now();
const at = (minutesAgo: number) => new Date(ANCHOR - minutesAgo * 60_000).toISOString();

const note = (name: string, device: string, minutesAgo: number, type: AssetNote['spec']['type'], text: string, link?: { url: string; title?: string }): AssetNote => ({
  metadata: { name, namespace: 'default', creationTimestamp: at(minutesAgo) },
  spec: { author: { username: 'tech@example.com' }, targetRef: { apiGroup: 'fleet.datumapis.com', kind: 'Device', name: device, uid: `synthetic-${device}` }, type, text, ...(link && { links: [link] }) },
});

const created: AssetNote[] = [];
const NOTES: AssetNote[] = [
  note('note-psu', FIXTURE_NAMES.server, 120, 'Ticket', 'PSU 2 fan noisy; replacement ordered', { url: 'https://example.com/tickets/OPS-1234', title: 'OPS-1234' }),
  note('note-racked', FIXTURE_NAMES.server, 7 * 24 * 60, 'Note', 'Racked and cabled; as-built photo linked', { url: 'https://example.com/photos/a01-01' }),
];

export const fixtureNotes = (device: string) => [...created, ...NOTES].filter((item) => item.spec.targetRef.name === device);

export function fixtureCreateNote(input: AssetNote): AssetNote {
  // As Milo's author webhook does, the stored author is the caller, whatever the client sent.
  const saved: AssetNote = { ...input, metadata: { ...input.metadata, name: `${input.metadata.generateName ?? 'note-'}${created.length + 1}`, creationTimestamp: new Date().toISOString() }, spec: { ...input.spec, author: { username: 'staff@example.com' } } };
  created.unshift(saved);
  return saved;
}
