// Server page › History (proposal slice P5): a server's changes and
// operations as the sentences Fleet's ActivityPolicies make
// (docs/development/activity-policies.md), read from Milo's ActivityQuery in
// the provider project. Each entry keeps the policy's sentence as written,
// with its actor, the reason the writer gave and the bulk request ID inside
// it. Nothing here writes a sentence of its own.
//
// When the host gives plugins its <ActivityTimeline> (slice 22), the
// History tab can hand this same filter to it; the seam is ServerHistory in
// components/server-history.tsx.

import { useInfiniteQuery, useQuery } from '@tanstack/react-query';
import { HISTORY_WORDS as W } from '../../../shared/wording';
import { PLUGIN_ID, PROVIDER_PROJECT, USE_FIXTURES, proxyFetch } from './api';

/** An Activity, as Milo's ActivityQuery returns it: the fields the tab reads. */
export interface RawActivity {
  metadata: { name: string; creationTimestamp?: string };
  spec: {
    summary: string;
    changeSource?: string;
    relatedUIDs?: string[];
    actor?: { type?: string; name?: string };
    resource?: { apiGroup?: string; kind?: string; name?: string; uid?: string };
    links?: { marker?: string; resource?: { kind?: string; name?: string } }[];
  };
}

export type HistoryCategory = 'change' | 'operation' | 'note';
export type ActorKind = 'person' | 'fleet' | 'other';

export interface HistoryEntry {
  id: string;
  time?: string;
  category: HistoryCategory;
  /** The policy's sentence, with the server's name as staff read it. */
  sentence: string;
  actor: { kind: ActorKind; label: string; name?: string };
  /** The reason the writer gave, when the sentence carries one. */
  reason?: string;
  /** The bulk request this write belongs to (P3), from its reason. */
  requestId?: string;
  kind?: string;
  /** For a note's activity ("added a note to device …"), the AssetNotes it names: the tab shows a listed note once, as itself. */
  notes?: string[];
}

const OPERATION_KINDS = new Set(['DevicePowerOperation', 'DeviceCommissioning', 'DeviceWipe', 'DeviceWipeRequest', 'DeviceInstallation', 'DeviceBMCReset']);
const REQUEST = /\s*\(request (r-[0-9a-f]{8})\)/;

/**
 * Who wrote it. Fleet's controllers sign in as …@fleet.datumapis.com (with or
 * without system:) and read as Fleet, whatever type Milo gives them. A
 * person is a user Milo marks as a human change and who is not a service
 * identity (system:…, or …@….miloapis.com such as netbox-provider and service
 * accounts); everything else is named as itself, never counted as people.
 * Milo types Fleet's controllers system/system and staff user/human.
 */
export function actorOf(actor: RawActivity['spec']['actor'], changeSource?: string): HistoryEntry['actor'] {
  const name = actor?.name;
  if (name && /@fleet\.datumapis\.com$/.test(name.replace(/^system:/, ''))) return { kind: 'fleet', label: W.fleet, name };
  const service = !name || name.startsWith('system:') || /\.miloapis\.com$/.test(name);
  if (!service && actor?.type === 'user' && changeSource !== 'system') return { kind: 'person', label: name, name };
  return { kind: 'other', label: name?.replace(/^system:/, '') ?? '', name };
}

/**
 * One activity as a History entry. The reason is what follows the
 * policy's ": " after the action, and the request ID is the "(request
 * r-…)" P3 puts at its end. `label` swaps the Device's record name for its
 * display name in the sentence.
 */
export function historyEntry(raw: RawActivity, label?: { from: string; to: string }): HistoryEntry {
  const kind = raw.spec.resource?.kind;
  const summary = raw.spec.summary ?? '';
  const requestId = REQUEST.exec(summary)?.[1];
  const withoutRequest = summary.replace(REQUEST, '');
  const actor = actorOf(raw.spec.actor, raw.spec.changeSource);
  // The policies end a person's sentence with ": <reason>" when the writer gave one. The sentence before it names records by
  // their object names, which cannot hold ": ", so the first ": " starts the reason. Fleet's and other services' sentences
  // are left whole: an outcome's ": <why it failed>" is part of what happened, not a reason someone gave.
  const reasonAt = actor.kind === 'person' ? withoutRequest.indexOf(': ') : -1;
  const reason = reasonAt > 0 ? withoutRequest.slice(reasonAt + 2).trim() : undefined;
  let sentence = reasonAt > 0 ? withoutRequest.slice(0, reasonAt) : withoutRequest;
  if (label && label.from !== label.to) sentence = sentence.split(label.from).join(label.to);
  const notes = kind === 'AssetNote'
    ? [...new Set([raw.spec.resource?.name, ...(raw.spec.links ?? []).filter((link) => link.resource?.kind === 'AssetNote').map((link) => link.resource?.name)].filter((name): name is string => !!name))]
    : [];
  return {
    id: raw.metadata.name,
    ...(raw.metadata.creationTimestamp && { time: raw.metadata.creationTimestamp }),
    category: kind === 'AssetNote' ? 'note' : kind && OPERATION_KINDS.has(kind) ? 'operation' : 'change',
    ...(notes.length && { notes }),
    sentence,
    actor,
    ...(reason && { reason }),
    ...(requestId && { requestId }),
    ...(kind && { kind }),
  };
}

/** The filter Fleet's activity docs give for one server: its own record, its sale settings, and everything that links its UID. */
export function serverFilter(device: { name: string; uid: string }): string {
  const quote = (value: string) => `'${value.replace(/\\/g, '\\\\').replace(/'/g, "\\'")}'`;
  return `${quote(device.uid)} in spec.relatedUIDs || (spec.resource.kind == 'Device' && spec.resource.name == ${quote(device.name)}) || (spec.resource.kind == 'MachineCapacity' && spec.resource.name == ${quote(`device-${device.uid}`)})`;
}

/**
 * Milo answers one ActivityQuery for at most 30 days, so the tab reads a
 * 30-day window at a time, newest first, and Load older steps back a window
 * once one is read to its end, up to HISTORY_DAYS.
 */
export const WINDOW_DAYS = 30;
export const HISTORY_DAYS = 90;
const PAGE = 50;

interface QueryResult { status?: { results?: RawActivity[]; continue?: string } }

/**
 * Which 30-day window, counting back from `anchor`, and where in it. The
 * anchor is fixed when the tab first reads, so a window's bounds do not move
 * between pages of the same window or between Load older clicks.
 */
export interface HistoryPage { anchor: number; window: number; cursor?: string }

const DAY = 86_400_000;
const windowBounds = (page: HistoryPage) => ({ startTime: new Date(page.anchor - (page.window + 1) * WINDOW_DAYS * DAY).toISOString(), endTime: new Date(page.anchor - page.window * WINDOW_DAYS * DAY).toISOString() });

async function activityQuery(filter: string, page: HistoryPage, limit = PAGE): Promise<{ items: RawActivity[]; next?: string }> {
  if (USE_FIXTURES) return (await import('./history-fixtures')).fixtureActivityQuery(filter, page.window === 0 ? page.cursor : 'end');
  // An ActivityQuery is a read: posting it returns results and stores nothing, like an access review.
  const result = await proxyFetch<QueryResult>(PROVIDER_PROJECT, '/apis/activity.miloapis.com/v1alpha1/activityqueries', {
    method: 'POST',
    body: { apiVersion: 'activity.miloapis.com/v1alpha1', kind: 'ActivityQuery', spec: { ...windowBounds(page), limit, filter, ...(page.cursor && { continue: page.cursor }) } },
  });
  return { items: result.status?.results ?? [], ...(result.status?.continue && { next: result.status.continue }) };
}

/** A server's history, a page at a time, newest first. */
export function useServerHistory(device: { name: string; uid?: string } | undefined) {
  return useInfiniteQuery({
    queryKey: [PLUGIN_ID, 'server-history', PROVIDER_PROJECT, device?.name, device?.uid],
    queryFn: async ({ pageParam }) => ({ page: pageParam, ...(await activityQuery(serverFilter({ name: device!.name, uid: device!.uid! }), pageParam)) }),
    initialPageParam: { anchor: Date.now(), window: 0 } as HistoryPage,
    getNextPageParam: (last): HistoryPage | undefined => last.next ? { ...last.page, cursor: last.next }
      : (last.page.window + 1) * WINDOW_DAYS < HISTORY_DAYS ? { anchor: last.page.anchor, window: last.page.window + 1 } : undefined,
    enabled: !!device?.uid,
    retry: false,
    staleTime: 30_000,
  });
}

/** Every entry of one bulk request (P3), across servers: the request ID is in each write's reason. */
export function requestFilter(requestId: string): string {
  return `spec.summary.contains('(request ${requestId.replace(/[^a-z0-9-]/g, '')})')`;
}

/** The 30-day window, counting back from now, that holds a moment. */
export const windowOf = (time: string | undefined, now = Date.now()) => {
  const at = time ? Date.parse(time) : NaN;
  return Number.isFinite(at) ? Math.max(0, Math.floor((now - at) / (WINDOW_DAYS * 86_400_000))) : 0;
};

/** The most entries the request dialog reads; past it, it says the list is partial. */
export const REQUEST_LIMIT = 2_000;

/**
 * Every entry of one bulk request that carries its request ID: the writes
 * people made under it. Read from the window that holds the entry it was
 * opened from and the window before it, so a request that ran across a
 * window's edge is whole; page by page to the end, up to REQUEST_LIMIT.
 */
export function useRequestHistory(requestId: string | undefined, window = 0) {
  return useQuery({
    queryKey: [PLUGIN_ID, 'request-history', PROVIDER_PROJECT, requestId, window],
    queryFn: async () => {
      const anchor = Date.now();
      const items: RawActivity[] = [];
      let partial = false;
      for (const at of [window, window + 1]) {
        if (at * WINDOW_DAYS >= HISTORY_DAYS) break;
        let cursor: string | undefined;
        do {
          const page = await activityQuery(requestFilter(requestId!), { anchor, window: at, ...(cursor && { cursor }) }, 500);
          items.push(...page.items);
          cursor = page.next;
          if (items.length >= REQUEST_LIMIT) { partial = !!cursor || at === window; cursor = undefined; break; }
        } while (cursor);
        if (items.length >= REQUEST_LIMIT) break;
      }
      const unique = [...new Map(items.map((item) => [item.metadata.name, item])).values()];
      return { items: unique, partial };
    },
    enabled: !!requestId,
    retry: false,
    staleTime: 30_000,
  });
}
