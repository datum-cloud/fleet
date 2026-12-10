// Notes on a server (decision D18, with D10 option A): an immutable Fleet kind,
// AssetNote, in the provider project's inventory namespace. A note names its
// target, has a kind (Info, Success, Warning, Danger), text and optional
// links; admission sets the author, so nobody can forge it. The kind is being
// built in its own draft PR against feat/manual-inventory-records; this is
// written against the shape D10 A describes and is checked against that PR's
// types when it lands. Until the API's discovery lists the kind with list
// and create, the History tab hides the composer and says notes are coming:
// "not on this API yet", never "no notes".

import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import type { ObjectMeta } from '../../../shared/fleet-api';
import { ApiError, PLUGIN_ID, PROVIDER_PROJECT, USE_FIXTURES, listAllPages, proxyFetch } from './api';
import { INVENTORY_NAMESPACE } from './inventory-namespace';

export type NoteKind = 'Info' | 'Success' | 'Warning' | 'Danger';
export const NOTE_KINDS: NoteKind[] = ['Info', 'Success', 'Warning', 'Danger'];

export interface AssetNote {
  apiVersion?: string;
  kind?: string;
  metadata: ObjectMeta & { generateName?: string };
  spec: {
    targetRef: { apiGroup: string; kind: string; name: string; uid?: string };
    kind: NoteKind;
    text: string;
    links?: { url: string; title?: string }[];
  };
  status?: { author?: { username: string } };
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
    const notes = (await listAllPages<AssetNote>(PROVIDER_PROJECT, NOTES)).filter((note) => isNoteOn(note, device));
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

/** The note a staff member writes; the API adds the author. */
export function noteRequest(device: { name: string; uid?: string }, kind: NoteKind, text: string, link?: string): AssetNote {
  return {
    apiVersion: 'fleet.datumapis.com/v1alpha1',
    kind: 'AssetNote',
    metadata: { name: '', generateName: `${device.name.slice(0, 50).replace(/[.-]+$/, '')}-note-`, namespace: INVENTORY_NAMESPACE },
    spec: { targetRef: { apiGroup: 'fleet.datumapis.com', kind: 'Device', name: device.name, ...(device.uid && { uid: device.uid }) }, kind, text: text.trim(), ...(link?.trim() && { links: [{ url: link.trim() }] }) },
  };
}

export async function createNote(note: AssetNote): Promise<AssetNote> {
  if (USE_FIXTURES) return (await import('./notes-fixtures')).fixtureCreateNote(note);
  const { name: _name, ...metadata } = note.metadata;
  return proxyFetch<AssetNote>(PROVIDER_PROJECT, NOTES, { method: 'POST', body: { ...note, metadata } });
}

export function useAddNote(device: { name: string; uid?: string } | undefined) {
  const client = useQueryClient();
  return useMutation({
    mutationFn: (input: { kind: NoteKind; text: string; link?: string }) => createNote(noteRequest(device!, input.kind, input.text, input.link)),
    onSuccess: () => void client.invalidateQueries({ queryKey: notesKey(device) }),
  });
}
