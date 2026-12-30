// The dialog of a staff request that erases a server (Wipe and Recover): a
// reason, a confirmation naming the server, one POST, and the latest request's
// outcome beside the button. What it is for, when it is blocked and what it
// sends come from device-wipe.tsx and device-recovery.tsx.
import { Button } from '@datum-cloud/datum-ui/button';
import { Input } from '@datum-cloud/datum-ui/input';
import { Label } from '@datum-cloud/datum-ui/label';
import { useQueryClient, type QueryKey } from '@tanstack/react-query';
import { useContext, useEffect, useId, useLayoutEffect, useRef, useState, type FormEvent, type ReactNode } from 'react';
import type { Device } from '../../../shared/fleet-api';
import { REFUSED_WORDS } from '../../../shared/wording';
import { ApiError } from '../lib/api';
import type { WipeOutcome } from '../lib/device-wipe';
import { labelWithModel } from '../lib/display-names';
import { fleetRefusal } from '../lib/failure';
import { InventoryOperationContext, InventoryOperationGenerationContext, InventoryOperationInvalidated, InventoryOperationScope, type InventoryOperation } from '../lib/inventory-operation';
import { InventoryDraftGuard, InventoryForm, InventoryFormSurface } from './inventory-form-surface';
import { PowerOutcomeBadge } from './device-power';

/** The words one such request needs: WIPE_WORDS and RECOVER_WORDS. */
export interface EraseWords {
  title: (server: string) => string;
  reason: string;
  confirm: (server: string) => string;
  send: (server: string) => string;
  sending: string;
  cancel: string;
  back: string;
  next: string;
  discard: string;
  requested: string;
  /** Said when `pin` changed under an open confirmation. */
  moved?: string;
  blocked: { uncertain: string };
  outcome: { denied: string; rejected: string; notSent: string; sessionChanged: string; unknownSent: string; unknown: string };
}

const HOUR = 3_600_000;

function failureMessage(error: unknown, sent: boolean, W: EraseWords): { message: string; uncertain: boolean } {
  if (error instanceof InventoryOperationInvalidated) return { message: error.dispatched ? W.outcome.unknownSent : W.outcome.sessionChanged, uncertain: error.dispatched };
  const refusal = fleetRefusal(error);
  if (refusal) return { message: REFUSED_WORDS.notCreated(refusal), uncertain: false };
  if (error instanceof ApiError && error.status === 422) return { message: W.outcome.rejected, uncertain: false };
  if (error instanceof ApiError && [401, 403].includes(error.status)) return { message: W.outcome.denied, uncertain: false };
  // Before the POST went out, nothing can have been created.
  if (!sent) return { message: W.outcome.notSent, uncertain: false };
  return { message: W.outcome.unknown, uncertain: true };
}

/** Requests sent and never answered, by kind and server: a second POST would be a second request, so the control stays off for them until the page loads anew. */
const unanswered = new Set<string>();
/** For tests: a fresh page. */
export const forgetUnanswered = () => unanswered.clear();

/** The server a Servers row opens a dialog for: its Device and incarnation, and the name the row shows. */
export interface EraseTarget { device: string; uid: string; label: string }

/** Open from the start, with no trigger: closing calls onClose. */
export interface OpenedErase { onClose: () => void; onDone?: (text: string) => void }

export interface EraseRow {
  target: EraseTarget | undefined;
  /** The Device as the page reads it now, so the dialog checks and sends what the list currently shows. */
  deviceOf: (name: string) => Device | undefined;
  onClose: () => void;
  onDone?: (text: string) => void;
}

/** The Device a row's dialog is open for, while the page still reads the one the row offered. */
export function useRowDevice({ target, deviceOf, onClose }: EraseRow): Device | undefined {
  const device = target && deviceOf(target.device);
  const gone = !!target && device?.metadata.uid !== target.uid;
  // A Device read again as another incarnation, or no longer listed, is not the server the row offered.
  useEffect(() => { if (gone) onClose(); }, [gone, onClose]);
  return gone ? undefined : device;
}

export function EraseSurface({ kind, device, label, opened, words: W, block: blocked, permitted, offered = true, pin, note, latest, send: create, invalidates }: {
  /** Names the test ids and the request in `unanswered`. */
  kind: 'wipe' | 'recover';
  device: Device;
  label: string;
  opened?: OpenedErase;
  words: EraseWords;
  /** Why it cannot be sent now. */
  block: string | undefined;
  /** False hides it all: the caller may not create the request. */
  permitted: boolean;
  /** False hides the button, and leaves an open dialog and the latest outcome. */
  offered?: boolean;
  /** What the request names beyond the Device. When it changes, a confirmation given for the old one no longer counts. */
  pin?: string;
  /** Said above the form. */
  note?: ReactNode;
  /** The newest request, for the outcome beside the button. */
  latest?: { outcome: WipeOutcome; finishedAt?: string };
  send: (reason: string, operation: InventoryOperation) => Promise<unknown>;
  invalidates: QueryKey[];
}) {
  const client = useQueryClient();
  const session = useContext(InventoryOperationContext);
  const generation = useContext(InventoryOperationGenerationContext);
  const scope = useRef(new InventoryOperationScope());
  const [open, setOpenState] = useState(!!opened);
  const [reason, setReason] = useState('');
  const [confirming, setConfirming] = useState(false);
  const [pending, setPending] = useState(false);
  const [message, setMessage] = useState('');
  // A create whose outcome is unknown may still land, and a second POST would be a second
  // request, so the control stays off until the page is loaded again.
  const key = `${kind}/${device.metadata.name}/${device.metadata.uid ?? ''}`;
  const [, setUnanswered] = useState(0);
  const uncertain = unanswered.has(key);
  const block = blocked ?? (uncertain ? W.blocked.uncertain : undefined);
  const confirmed = useRef<string | undefined>(undefined);
  const hintID = useId();
  const closed = useRef(opened?.onClose);
  closed.current = opened?.onClose;
  const setOpen = (next: boolean) => { setOpenState(next); if (!next) closed.current?.(); };
  useEffect(() => () => scope.current.invalidate(), []);
  useLayoutEffect(() => {
    const invalidate = () => scope.current.invalidate();
    const visibility = () => { if (document.visibilityState === 'hidden') invalidate(); };
    window.addEventListener('pagehide', invalidate);
    document.addEventListener('visibilitychange', visibility);
    return () => { window.removeEventListener('pagehide', invalidate); document.removeEventListener('visibilitychange', visibility); };
  }, []);
  // A changed Device, session or generation ends the open request, so the confirmation never names a state the page no longer shows.
  const shown = useRef<unknown[] | undefined>(undefined);
  useLayoutEffect(() => {
    const now = [device.metadata.uid, device.metadata.resourceVersion, session, generation];
    const changed = shown.current && now.some((value, index) => value !== shown.current![index]);
    shown.current = now;
    // The menu's dialog opens on its first render with a scope of its own (again after StrictMode's remount); only a later change ends it.
    if (opened && !changed) { scope.current = new InventoryOperationScope(); return; }
    scope.current.invalidate();
    setOpenState(false); setReason(''); setConfirming(false);
    if (changed) closed.current?.();
  }, [device.metadata.uid, device.metadata.resourceVersion, session, generation]);
  // The confirmation was for what `pin` named then: ask again rather than send something staff did not see.
  useLayoutEffect(() => {
    if (!confirming || pending || pin === confirmed.current) return;
    setConfirming(false); setMessage(W.moved ?? '');
  }, [pin, confirming, pending, W]);
  if (!permitted) return null;
  const server = labelWithModel(device);
  const dirty = open && !!reason;
  function dismiss() {
    if (pending) return;
    if (dirty && !uncertain && !window.confirm(W.discard)) return;
    scope.current.invalidate(); setReason(''); setConfirming(false); setOpen(false);
  }
  async function send() {
    if (pending || block || pin !== confirmed.current) return;
    const operation = scope.current.begin(session);
    setPending(true); setMessage('');
    try {
      await create(reason, operation);
      setReason(''); setConfirming(false); setMessage(W.requested);
      opened?.onDone?.(W.requested);
      setOpen(false);
    } catch (error) {
      const failure = failureMessage(error, operation.sent, W);
      setMessage(failure.message);
      if (failure.uncertain) { unanswered.add(key); setUnanswered(count => count + 1); setConfirming(false); }
    } finally {
      setPending(false);
      for (const queryKey of invalidates) await client.invalidateQueries({ queryKey });
    }
  }
  function submit(event: FormEvent) {
    event.preventDefault();
    if (block) return;
    if (!confirming) { confirmed.current = pin; setMessage(''); setConfirming(true); return; }
    void send();
  }
  // The menu's dialog says why it cannot send beside its form; the button says it as its tooltip.
  const hint = block ? { id: hintID, text: block } : undefined;
  const status = <p role="status" className="inventory-management-status">{message || (opened && block) || ''}</p>;
  const outcome = latest?.outcome;
  const finished = latest?.finishedAt ? Date.parse(latest.finishedAt) : NaN;
  const recent = !opened && outcome && (outcome.tone === 'progress' || !(Date.now() - finished > HOUR));
  const form = <InventoryForm onSubmit={submit} message={uncertain ? message : ''}>
    {note}
    <fieldset className="inventory-form-gate" disabled={pending || confirming || !!block}>
      <Label>{W.reason}<Input required maxLength={512} value={reason} onChange={event => setReason(event.target.value)} /></Label>
    </fieldset>
    {confirming && <p className="inventory-power-confirm" role="alert" title={`${device.metadata.name} · system ${device.spec.identity.systemUUID}`}>
      <strong>{W.confirm(server)}</strong>
    </p>}
    <div className="inventory-form-actions">
      <Button type="secondary" theme="outline" size="small" htmlType="button" disabled={pending} onClick={confirming ? () => setConfirming(false) : dismiss}>{confirming ? W.back : W.cancel}</Button>
      <Button type={confirming ? 'danger' : 'primary'} theme="solid" size="small" htmlType="submit" disabled={pending || !!block}>
        {pending ? W.sending : confirming ? W.send(server) : W.next}
      </Button>
    </div>
  </InventoryForm>;
  if (!offered && !open && !recent) return null;
  return <section className="inventory-management inventory-power-control inventory-wipe-control" aria-label={label}>
    {open && <InventoryDraftGuard dirty={dirty} pending={pending} uncertain={false} />}
    <InventoryFormSurface open={open} title={W.title(server)} status={status} hint={opened ? undefined : hint} onDismiss={dismiss}
      trigger={opened || !offered ? undefined : <Button type="secondary" theme="outline" size="small" htmlType="button" disabled={!!block} aria-describedby={hint?.id} data-testid={`fleet-plugin-${kind}`}
        onClick={() => { if (block) return; scope.current = new InventoryOperationScope(); setReason(''); setConfirming(false); setMessage(''); setOpen(true); }}>{label}</Button>}>
      {form}
    </InventoryFormSurface>
    {recent && <span data-testid={`fleet-plugin-${kind}-outcome`}><PowerOutcomeBadge outcome={outcome} prefix={label} /></span>}
  </section>;
}
