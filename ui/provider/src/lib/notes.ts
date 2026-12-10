// Notes on a server (decision D18, with D10 option A): an immutable Fleet kind,
// AssetNote, in the provider project's inventory namespace. A note names its
// target by group, kind, name and UID, has a type (Note, WipeRecord, Ticket),
// text and optional HTTPS links. Admission writes the caller into
// spec.author, so nobody can write a note in another's name; the client sends
// its own identity, as Milo replaces it and plain clusters require it.
// Checked against the AssetNote kind in fleet#534
// (docs/development/asset-notes.md there).
// Until the API's discovery lists the kind with list and create, the History
// tab hides the composer and says notes are coming: "not on this API yet",
// never "no notes".

import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import type { ObjectMeta } from '../../../shared/fleet-api';
import { ApiError, PLUGIN_ID, PROVIDER_PROJECT, USE_FIXTURES, listAllPages, proxyFetch } from './api';
import { INVENTORY_NAMESPACE } from './inventory-namespace';
import { CALLER_KEY, fetchCaller, type Caller } from './device-power';

/** The caller's username could not be read, so no note was sent. */
export class NoCallerError extends Error {
  constructor(readonly cause: unknown) { super('The caller could not be read'); }
}

export type NoteType = 'Note' | 'WipeRecord' | 'Ticket';
export const NOTE_TYPES: NoteType[] = ['Note', 'WipeRecord', 'Ticket'];
/** The API's limits (asset-notes.md): text 1 to 8192 characters, not blank; links HTTPS, up to 2048 characters. */
export const NOTE_TEXT_MAX = 8192;
export const NOTE_LINK_MAX = 2048;
export const isNoteLink = (url: string) => url.length <= NOTE_LINK_MAX && /^https:\/\/\S+$/.test(url);

export interface AssetNote {
  apiVersion?: string;
  kind?: string;
  metadata: ObjectMeta & { generateName?: string };
  spec: {
    /** Set by admission to the caller; the client sends its own identity. */
    author: { username: string; uid?: string };
    targetRef: { apiGroup: string; kind: string; name: string; uid: string };
    type: NoteType;
    text: string;
    links?: { url: string; title?: string }[];
  };
}

const NOTES = `/apis/fleet.datumapis.com/v1alpha1/namespaces/${INVENTORY_NAMESPACE}/assetnotes`;

/** The notes read: `available` false when the API does not serve the kind yet. */
export interface NotesRead { available: boolean; notes: AssetNote[] }

/** Whether a note is on this Device: its group, kind, name and, when the Device has one, its incarnation (UID). */
export const isNoteOn = (note: AssetNote, device: { name: string; uid?: string }) => {
  const target = note.spec.targetRef;
  return target.apiGroup === 'fleet.datumapis.com' && target.kind === 'Device' && target.name === device.name && (!device.uid || target.uid === device.uid);
};

export async function fetchNotes(device: { name: string; uid?: string }): Promise<NotesRead> {
  if (USE_FIXTURES) return { available: true, notes: (await import('./notes-fixtures')).fixtureNotes(device.name) };
  try {
    // The API's discovery says whether it serves the kind and lets staff create notes. Staging Milo answers a list of a
    // kind it does not serve with 403 (read 2026-12-10), so a list error cannot tell "not here yet" from "not allowed".
    const discovery = await proxyFetch<{ resources?: { name: string; verbs?: string[] }[] }>(PROVIDER_PROJECT, '/apis/fleet.datumapis.com/v1alpha1');
    const served = discovery.resources?.find((resource) => resource.name === 'assetnotes');
    if (!served?.verbs?.includes('create') || !served.verbs.includes('list')) return { available: false, notes: [] };
    // The kind declares spec.targetRef.uid selectable: list this Device's notes, not the namespace's.
    const path = device.uid ? `${NOTES}?fieldSelector=${encodeURIComponent(`spec.targetRef.uid=${device.uid}`)}` : NOTES;
    // An API that does not honour selectable fields answers 400: list the namespace instead; isNoteOn filters either way.
    const listed = await listAllPages<AssetNote>(PROVIDER_PROJECT, path).catch((error) => {
      if (path !== NOTES && error instanceof ApiError && error.status === 400) return listAllPages<AssetNote>(PROVIDER_PROJECT, NOTES);
      throw error;
    });
    const notes = listed.filter((note) => isNoteOn(note, device));
    return { available: true, notes };
  } catch (error) {
    if (error instanceof ApiError && error.status === 404) return { available: false, notes: [] };
    throw error;
  }
}

export const notesKey = (device?: { name: string; uid?: string }) => [PLUGIN_ID, 'asset-notes', PROVIDER_PROJECT, device?.name, device?.uid] as const;

export function useNotes(device: { name: string; uid?: string } | undefined) {
  return useQuery({ queryKey: notesKey(device), queryFn: () => fetchNotes(device!), enabled: !!device, retry: false, staleTime: 30_000 });
}

/** The note a staff member writes, about one Device incarnation, as the caller. */
export function noteRequest(device: { name: string; uid: string }, author: Caller, type: NoteType, text: string, link?: string): AssetNote {
  return {
    apiVersion: 'fleet.datumapis.com/v1alpha1',
    kind: 'AssetNote',
    metadata: { name: '', generateName: `${device.name.slice(0, 50).replace(/[.-]+$/, '')}-note-`, namespace: INVENTORY_NAMESPACE },
    spec: { author: { username: author.username, ...(author.uid && { uid: author.uid }) }, targetRef: { apiGroup: 'fleet.datumapis.com', kind: 'Device', name: device.name, uid: device.uid }, type, text: text.trim(), ...(link?.trim() && { links: [{ url: link.trim() }] }) },
  };
}

export async function createNote(note: AssetNote): Promise<AssetNote> {
  if (USE_FIXTURES) return (await import('./notes-fixtures')).fixtureCreateNote(note);
  const { name: _name, ...metadata } = note.metadata;
  return proxyFetch<AssetNote>(PROVIDER_PROJECT, NOTES, { method: 'POST', body: { ...note, metadata } });
}

export function useAddNote(device: { name: string; uid: string } | undefined) {
  const client = useQueryClient();
  return useMutation({
    mutationFn: async (input: { type: NoteType; text: string; link?: string }) => {
      // The kind requires an author and Milo replaces it with the caller; without the caller nothing is sent.
      const caller = await client.fetchQuery({ queryKey: CALLER_KEY, queryFn: fetchCaller, staleTime: 5 * 60_000 }).catch((error: unknown) => { throw new NoCallerError(error); });
      return createNote(noteRequest(device!, caller, input.type, input.text, input.link));
    },
    onSuccess: () => void client.invalidateQueries({ queryKey: notesKey(device) }),
  });
}
