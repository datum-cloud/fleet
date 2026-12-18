// Server page › History (proposal slice P5; frame "Proposal — Server page ·
// History & notes"): changes, operations and notes in one timeline, newest
// first, grouped by day. Changes and operations are Fleet's ActivityPolicy
// sentences (lib/history.ts); notes are AssetNotes (lib/notes.ts, D18 with
// D10 A). A bulk request's entries open together from its request ID.
//
// Seam for slice 22: when the host gives plugins <ActivityTimeline>, render
// it here with serverFilter(device) and keep the notes and the bulk dialog.

import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { Button } from '@datum-cloud/datum-ui/button';
import { ButtonGroup } from '@datum-cloud/datum-ui/button-group';
import { Dialog } from '@datum-cloud/datum-ui/dialog';
import { Input } from '@datum-cloud/datum-ui/input';
import { Label } from '@datum-cloud/datum-ui/label';
import { Textarea } from '@datum-cloud/datum-ui/textarea';
import { Text } from '@datum-cloud/datum-ui/typography';
import { useId, useMemo, useState, type ReactNode } from 'react';
import type { Device } from '../../../shared/fleet-api';
import { HISTORY_WORDS as W } from '../../../shared/wording';
import { displayLabel } from '../lib/display-names';
import { readFailure, writeFailure } from '../lib/failure';
import { HISTORY_DAYS, historyEntry, useRequestHistory, useServerHistory, windowOf, type HistoryCategory, type HistoryEntry } from '../lib/history';
import { NOTE_TEXT_MAX, NOTE_TYPES, NoCallerError, isNoteLink, useAddNote, useNotes, type AssetNote, type NoteType } from '../lib/notes';
import { Panel, Pill, type Tone } from './fleet-ui';

/** A timeline item: an activity entry, or a note in the same shape. */
type Item = HistoryEntry & { note?: AssetNote };

const NOTE_TONE: Record<NoteType, Tone> = { Note: 'unknown', WipeRecord: 'info', Ticket: 'inUse' };
const CATEGORY_TONE: Record<HistoryCategory, Tone> = { change: 'inUse', operation: 'info', note: 'unknown' };

const noteItem = (note: AssetNote): Item => ({
  id: `note/${note.metadata.name}`,
  ...(note.metadata.creationTimestamp && { time: note.metadata.creationTimestamp }),
  category: 'note',
  sentence: note.spec.text,
  actor: { kind: 'person', label: note.spec.author.username, name: note.spec.author.username },
  note,
});

const dayKey = (time?: string) => time ? time.slice(0, 10) : '';
function dayLabel(key: string, now = new Date()) {
  if (!key) return W.noTime;
  const today = now.toISOString().slice(0, 10);
  const yesterday = new Date(now.getTime() - 86_400_000).toISOString().slice(0, 10);
  const words = W.date(new Date(`${key}T00:00:00Z`));
  return key === today ? `${W.today} · ${words}` : key === yesterday ? `${W.yesterday} · ${words}` : words;
}
const clock = (time?: string) => time ? W.time(time.slice(11, 16)) : '';

/** A titled part of the history: a Panel, or, inside a card that already has a heading (bare), a plain labelled region. */
function Part({ bare, title, count, aside, testId, children }: { bare?: boolean; title: string; count?: ReactNode; aside?: ReactNode; testId: string; children: ReactNode }) {
  if (!bare) return <Panel title={title} count={count} aside={aside} testId={testId}>{children}</Panel>;
  return <section role="region" aria-label={title} data-testid={testId} className="flex flex-col gap-2">{children}</section>;
}

/** `bare` drops the panels' own frames, for a card that already frames the history. */
export function ServerHistory({ device, bare = false }: { device: Device; bare?: boolean }) {
  const target = device.metadata.uid ? { name: device.metadata.name, uid: device.metadata.uid } : undefined;
  const history = useServerHistory(target);
  const notes = useNotes(target);
  const [category, setCategory] = useState<HistoryCategory | 'all'>('all');
  const [actor, setActor] = useState<'all' | 'person' | 'fleet'>('all');
  const [request, setRequest] = useState<{ id: string; window: number }>();
  const label = { from: device.metadata.name, to: displayLabel(device) };

  const items = useMemo<Item[]>(() => {
    const listed = new Set((notes.data?.notes ?? []).map((note) => note.metadata.name));
    // A listed note shows once, as itself, not again as its "added a note" activity. Until the list settles, and for an
    // activity whose note cannot be named, the note's activity waits or is left out rather than show a note twice.
    const entries = (history.data?.pages ?? []).flatMap((page) => page.items.map((raw) => historyEntry(raw, label)))
      .filter((entry) => entry.category !== 'note' || (notes.isSuccess && !!entry.notes?.length && !entry.notes.some((name) => listed.has(name))));
    const noted = (notes.data?.notes ?? []).map(noteItem);
    return [...entries, ...noted].sort((a, b) => (b.time ?? '').localeCompare(a.time ?? ''));
  }, [history.data, notes.data, label.from, label.to]);
  const counts = { all: items.length, change: 0, operation: 0, note: 0 } as Record<HistoryCategory | 'all', number>;
  for (const item of items) counts[item.category]++;
  const shown = items.filter((item) => (category === 'all' || item.category === category) && (actor === 'all' || item.actor.kind === actor));
  const days = [...new Set(shown.map((item) => dayKey(item.time)))];

  return (
    <div className="flex flex-col gap-3" data-testid="fleet-plugin-server-history">
      {notes.data?.available ? <NoteComposer device={target!} bare={bare} /> : notes.isError
        ? <Alert variant="warning"><AlertDescription>{W.notes.unreadable(readFailure(notes.error).reason)}</AlertDescription></Alert>
        : notes.data && <Text as="p" size="sm" textColor="muted" data-testid="fleet-plugin-notes-coming">{W.notes.coming}</Text>}
      <Part bare={bare} title={W.title} count={<Text size="xs" textColor="muted" data-testid="fleet-plugin-history-count">{W.count(items.length)}</Text>} aside={<Text size="xs" textColor="muted">{W.window(HISTORY_DAYS)} · {W.source}</Text>} testId="fleet-plugin-history">
        <div className="flex flex-col gap-3">
          <div className="flex flex-wrap items-center gap-3" data-testid="fleet-plugin-history-filters">
            <ButtonGroup aria-label={W.title}>
              {(['all', 'change', 'operation', 'note'] as const).map((value) => (
                <Button key={value} type={category === value ? 'primary' : 'secondary'} theme={category === value ? 'light' : 'outline'} size="small" htmlType="button" aria-pressed={category === value} onClick={() => setCategory(value)} data-testid={`fleet-plugin-history-filter-${value}`}>
                  {W.filters[value]} {counts[value]}
                </Button>
              ))}
            </ButtonGroup>
            <ButtonGroup aria-label={W.actors.label}>
              {(['all', 'person', 'fleet'] as const).map((value) => (
                <Button key={value} type={actor === value ? 'primary' : 'secondary'} theme={actor === value ? 'light' : 'outline'} size="small" htmlType="button" aria-pressed={actor === value} onClick={() => setActor(value)}>{W.actors[value]}</Button>
              ))}
            </ButtonGroup>
          </div>
          {history.isError && <Alert variant="warning"><AlertDescription>{W.unreadable(readFailure(history.error).reason)}</AlertDescription></Alert>}
          {history.isPending && target ? <Text as="p" size="sm" textColor="muted">{W.loading}</Text> : !shown.length ? <Text as="p" size="sm" textColor="muted" data-testid="fleet-plugin-history-empty">{items.length ? W.emptyFiltered : W.empty}</Text> : (
            <ol className="flex flex-col gap-3" aria-label={W.title}>
              {days.map((day) => (
                <li key={day} className="flex flex-col gap-1">
                  <Text as="h3" size="xs" weight="semibold" textColor="muted" className="uppercase tracking-wide">{dayLabel(day)}</Text>
                  <ol className="flex flex-col divide-y rounded-md border">
                    {shown.filter((item) => dayKey(item.time) === day).map((item) => <HistoryRow key={item.id} item={item} onRequest={setRequest} />)}
                  </ol>
                </li>
              ))}
            </ol>
          )}
          {history.hasNextPage && <Button type="secondary" theme="outline" size="small" htmlType="button" className="self-start" onClick={() => void history.fetchNextPage()} loading={history.isFetchingNextPage} data-testid="fleet-plugin-history-older">{W.loadOlder}</Button>}
        </div>
      </Part>
      <RequestDialog requestId={request?.id} window={request?.window} onClose={() => setRequest(undefined)} />
    </div>
  );
}

/** One entry: time, what it is, the sentence, then who, why and the bulk request it belongs to. */
function HistoryRow({ item, onRequest }: { item: Item; onRequest: (request: { id: string; window: number }) => void }) {
  const links = (item.note?.spec.links ?? []).filter((link) => isNoteLink(link.url));
  return (
    <li className="flex flex-col gap-0.5 px-3 py-2" data-testid="fleet-plugin-history-entry" data-category={item.category} data-actor={item.actor.kind}>
      <span className="flex flex-wrap items-center gap-2">
        <Text size="xs" textColor="muted" className="tabular-nums">{clock(item.time)}</Text>
        {item.note ? <Pill tone={NOTE_TONE[item.note.spec.type] ?? 'unknown'}>{item.note.spec.type === 'Note' ? W.categories.note : `${W.categories.note} · ${W.notes.types[item.note.spec.type] ?? item.note.spec.type}`}</Pill> : <Pill tone={CATEGORY_TONE[item.category]}>{W.categories[item.category]}</Pill>}
        <Text size="sm" weight="semibold" data-testid="fleet-plugin-history-sentence">{item.sentence}</Text>
      </span>
      <Text size="xs" textColor="muted" data-testid="fleet-plugin-history-meta">
        {item.note ? W.notes.by(item.actor.label) : item.actor.label}
        {item.reason && <> · {W.reason}: <span data-testid="fleet-plugin-history-reason">{item.reason}</span></>}
      </Text>
      {(item.requestId || links.length > 0) && (
        <span className="flex flex-wrap items-center gap-3">
          {item.requestId && <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link" onClick={() => onRequest({ id: item.requestId!, window: windowOf(item.time) })} data-testid="fleet-plugin-history-request">{W.bulk(item.requestId)}</Button>}
          {links.map((link, index) => <a key={`${index}-${link.url}`} className="fleet-link text-xs" href={link.url} target="_blank" rel="noreferrer noopener">{link.title || W.notes.openLink}</a>)}
        </span>
      )}
    </li>
  );
}

/** Every entry of one bulk request, across servers: what "part of request r-…" opens. */
function RequestDialog({ requestId, window, onClose }: { requestId?: string; window?: number; onClose: () => void }) {
  const read = useRequestHistory(requestId, window);
  const entries = (read.data?.items ?? []).map((raw) => ({ entry: historyEntry(raw), server: raw.spec.resource?.name }));
  const servers = new Set(entries.map((item) => /server (\S+)/.exec(item.entry.sentence)?.[1] ?? item.server)).size;
  return (
    <Dialog open={!!requestId} onOpenChange={(open) => !open && onClose()}>
      <Dialog.Content className="fleet-dialog w-full focus:outline-none sm:max-w-2xl">
        <Dialog.Header title={requestId ? W.bulkTitle(requestId) : ''} description={W.bulkDescription} className="border-b" />
        <Dialog.Body className="space-y-0">
          <div className="space-y-2 px-5" data-testid="fleet-plugin-history-request-dialog">
            {read.isPending ? <Text as="p" size="sm" textColor="muted">{W.bulkLoading}</Text> : read.isError ? <Alert variant="warning"><AlertDescription>{W.unreadable(readFailure(read.error).reason)}</AlertDescription></Alert> : <>
              <Text as="p" size="sm" weight="semibold" data-testid="fleet-plugin-history-request-servers">{W.bulkCount(servers)}</Text>
              {read.data?.partial && <Alert variant="warning" data-testid="fleet-plugin-history-request-partial"><AlertDescription>{W.bulkPartial(entries.length)}</AlertDescription></Alert>}
              <ol className="flex flex-col divide-y rounded-md border">
                {entries.map(({ entry }) => (
                  <li key={entry.id} className="flex flex-col gap-0.5 px-3 py-1.5">
                    <Text size="sm">{entry.sentence}</Text>
                    <Text size="xs" textColor="muted">{[entry.time && W.dateTime(entry.time.slice(0, 10), entry.time.slice(11, 16)), entry.actor.label, entry.reason && `${W.reason}: ${entry.reason}`].filter(Boolean).join(' · ')}</Text>
                  </li>
                ))}
              </ol>
            </>}
          </div>
        </Dialog.Body>
        <Dialog.Footer className="border-t"><Button type="quaternary" theme="outline" htmlType="button" onClick={onClose}>{W.bulkClose}</Button></Dialog.Footer>
      </Dialog.Content>
    </Dialog>
  );
}

/** Add a note: type, text and an optional link. The API records the caller as the author; a note cannot be changed after. */
function NoteComposer({ device, bare }: { device: { name: string; uid: string }; bare?: boolean }) {
  const add = useAddNote(device);
  const [type, setType] = useState<NoteType>('Note');
  const [text, setText] = useState('');
  const [link, setLink] = useState('');
  const [done, setDone] = useState(false);
  const ids = { text: useId(), link: useId() };
  const linkBad = !!link.trim() && !isNoteLink(link.trim());
  const submit = () => add.mutate({ type, text, ...(link.trim() && { link }) }, { onSuccess: () => { setText(''); setLink(''); setDone(true); } });
  return (
    <Part bare={bare} title={W.notes.title} testId="fleet-plugin-note-composer">
      <div className="flex flex-col gap-2">
        <ButtonGroup aria-label={W.notes.type}>
          {NOTE_TYPES.map((value) => <Button key={value} type={type === value ? 'primary' : 'secondary'} theme={type === value ? 'light' : 'outline'} size="small" htmlType="button" aria-pressed={type === value} onClick={() => setType(value)}>{W.notes.types[value]}</Button>)}
        </ButtonGroup>
        <Label htmlFor={ids.text}>{W.notes.text}</Label>
        <Textarea id={ids.text} value={text} onChange={(event) => { setText(event.target.value); setDone(false); }} rows={2} maxLength={NOTE_TEXT_MAX} aria-describedby={`${ids.text}-hint`} data-testid="fleet-plugin-note-text" />
        <Text as="p" id={`${ids.text}-hint`} size="xs" textColor={text.length >= NOTE_TEXT_MAX ? 'warning' : 'muted'}>{W.notes.textHint}{text.length > NOTE_TEXT_MAX * 0.9 && <> {W.notes.textCount(text.length, NOTE_TEXT_MAX)}</>}</Text>
        <Label htmlFor={ids.link}>{W.notes.link}</Label>
        <Input id={ids.link} value={link} onChange={(event) => setLink(event.target.value)} autoComplete="off" inputMode="url" data-testid="fleet-plugin-note-link" />
        {linkBad && <Text as="p" size="xs" textColor="warning">{W.notes.linkInvalid}</Text>}
        {add.isError && <Alert variant="destructive"><AlertDescription>{add.error instanceof NoCallerError ? W.notes.noCaller(readFailure(add.error.cause).reason) : W.notes.failed(writeFailure(add.error).reason)}</AlertDescription></Alert>}
        <span className="flex items-center gap-2">
          <Button type="primary" size="small" htmlType="button" disabled={!text.trim() || linkBad || add.isPending} loading={add.isPending} onClick={submit} data-testid="fleet-plugin-note-add">{add.isPending ? W.notes.adding : W.notes.add}</Button>
          {done && <Text size="xs" textColor="muted" role="status">{W.notes.added}</Text>}
        </span>
      </div>
    </Part>
  );
}
