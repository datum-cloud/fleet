// Staff Wipe on the Server page: a DeviceWipeRequest for a verified wipe of a
// free server, behind a confirmation naming it, and the latest request's
// outcome beside the button with its wipes in the tooltip. See "Server page:
// Wipe" in docs/development/staff-inventory-ui.md.
import { Button } from '@datum-cloud/datum-ui/button';
import { Input } from '@datum-cloud/datum-ui/input';
import { Label } from '@datum-cloud/datum-ui/label';
import { useQueryClient } from '@tanstack/react-query';
import { useContext, useEffect, useId, useLayoutEffect, useRef, useState, type FormEvent } from 'react';
import type { Device } from '../../../shared/fleet-api';
import { REFUSED_WORDS, WIPE_WORDS as W } from '../../../shared/wording';
import { ApiError } from '../lib/api';
import { useCaller, useCustody } from '../lib/device-power';
import { createWipeRequest, useWipePermission, useWipeRequests, wipeBlock, wipeOutcome, WIPE_QUERY_KEY } from '../lib/device-wipe';
import { labelWithModel } from '../lib/display-names';
import { fleetRefusal } from '../lib/failure';
import { InventoryOperationContext, InventoryOperationGenerationContext, InventoryOperationInvalidated, InventoryOperationReadyContext, InventoryOperationScope } from '../lib/inventory-operation';
import { OPERATIONS_QUERY_KEY } from '../lib/operations';
import { InventoryDraftGuard, InventoryForm, InventoryFormSurface } from './inventory-form-surface';
import { PowerOutcomeBadge } from './device-power';

const HOUR = 3_600_000;

function failureMessage(error: unknown, sent: boolean): { message: string; uncertain: boolean } {
  if (error instanceof InventoryOperationInvalidated) return { message: error.dispatched ? W.outcome.unknownSent : W.outcome.sessionChanged, uncertain: error.dispatched };
  const refusal = fleetRefusal(error);
  if (refusal) return { message: REFUSED_WORDS.notCreated(refusal), uncertain: false };
  if (error instanceof ApiError && error.status === 422) return { message: W.outcome.rejected, uncertain: false };
  if (error instanceof ApiError && [401, 403].includes(error.status)) return { message: W.outcome.denied, uncertain: false };
  // Before the POST went out, nothing can have been created.
  if (!sent) return { message: W.outcome.notSent, uncertain: false };
  return { message: W.outcome.unknown, uncertain: true };
}

/** Servers whose request was sent and never answered: a second POST would be a second request, so Wipe stays off for them until the page loads anew. */
const unanswered = new Set<string>();
/** For tests: a fresh page. */
export const forgetUnansweredWipes = () => unanswered.clear();

/** The server a Servers row's Wipe opens the dialog for: its Device and incarnation, and the name the row shows. */
export interface WipeTarget { device: string; uid: string; label: string }

/**
 * The Wipe button and its dialog. Hidden without the wipe request operator
 * role; disabled, with the reason as its tooltip, when the server cannot be
 * wiped now. Wiping erases every drive, so the dialog asks again, naming the
 * server, before it sends.
 */
export function DeviceWipeControl({ device, label = 'Wipe' }: { device: Device; label?: string }) {
  return <WipeSurface device={device} label={label} />;
}

/**
 * The same dialog, opened from a Servers row's menu: no button of its own.
 * It checks what the Server page checks before it sends, and says the result
 * with `onDone` once the request is created.
 */
export function WipeDialog({ target, deviceOf, onClose, onDone }: {
  target: WipeTarget | undefined;
  /** The Device as the page reads it now, so the dialog checks and sends what the list currently shows. */
  deviceOf: (name: string) => Device | undefined;
  onClose: () => void;
  onDone?: (text: string) => void;
}) {
  const device = target && deviceOf(target.device);
  const gone = !!target && device?.metadata.uid !== target.uid;
  // A Device read again as another incarnation, or no longer listed, is not the server the row offered.
  useEffect(() => { if (gone) onClose(); }, [gone, onClose]);
  if (!target || !device || gone) return null;
  return <WipeSurface key={`${target.device}/${target.uid}`} device={device} label={W.action} opened={{ onClose, onDone }} />;
}

function WipeSurface({ device, label, opened }: { device: Device; label: string; /** Open from the start, with no trigger: closing calls onClose. */ opened?: { onClose: () => void; onDone?: (text: string) => void } }) {
  const client = useQueryClient();
  const session = useContext(InventoryOperationContext);
  const ready = useContext(InventoryOperationReadyContext);
  const generation = useContext(InventoryOperationGenerationContext);
  const permission = useWipePermission(true);
  const permitted = permission.data === true && !permission.error;
  const caller = useCaller(permitted);
  const custody = useCustody(device);
  const requests = useWipeRequests(device, permitted);
  const scope = useRef(new InventoryOperationScope());
  const [open, setOpenState] = useState(!!opened);
  const [reason, setReason] = useState('');
  const [confirming, setConfirming] = useState(false);
  const [pending, setPending] = useState(false);
  const [message, setMessage] = useState('');
  // A create whose outcome is unknown may still land, and a second POST would be a second
  // request, so the control stays off until the page is loaded again.
  const key = `${device.metadata.name}/${device.metadata.uid ?? ''}`;
  const [, setUnanswered] = useState(0);
  const uncertain = unanswered.has(key);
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
  if (!permitted) return null;
  const server = labelWithModel(device);
  const block = wipeBlock(device, { custody: custody.data, custodyError: custody.error, requests: requests.data })
    ?? (caller.error ? W.blocked.caller : !caller.data || !ready || permission.isFetching ? W.checking : undefined)
    ?? (requests.error ? W.blocked.requestsUnreadable : undefined)
    ?? (!requests.data ? W.blocked.checkingRequests : undefined)
    ?? (uncertain ? W.blocked.uncertain : undefined);
  const dirty = open && !!reason;
  function dismiss() {
    if (pending) return;
    if (dirty && !uncertain && !window.confirm(W.discard)) return;
    scope.current.invalidate(); setReason(''); setConfirming(false); setOpen(false);
  }
  async function send() {
    if (!caller.data || pending || block) return;
    const operation = scope.current.begin(session);
    setPending(true); setMessage('');
    try {
      await createWipeRequest(device, reason, caller.data, operation);
      setReason(''); setConfirming(false); setMessage(W.requested);
      opened?.onDone?.(W.requested);
      setOpen(false);
    } catch (error) {
      const failure = failureMessage(error, operation.sent);
      setMessage(failure.message);
      if (failure.uncertain) { unanswered.add(key); setUnanswered(count => count + 1); setConfirming(false); }
    } finally {
      setPending(false);
      await client.invalidateQueries({ queryKey: WIPE_QUERY_KEY });
      await client.invalidateQueries({ queryKey: OPERATIONS_QUERY_KEY });
    }
  }
  function submit(event: FormEvent) {
    event.preventDefault();
    if (block) return;
    if (!confirming) { setConfirming(true); return; }
    void send();
  }
  // The menu's dialog says why it cannot send beside its form; the button says it as its tooltip.
  const hint = block ? { id: hintID, text: block } : undefined;
  const status = <p role="status" className="inventory-management-status">{message || (opened && block) || ''}</p>;
  const latest = requests.data?.[0];
  const outcome = latest && wipeOutcome(latest);
  const finished = latest?.status?.finishedAt ? Date.parse(latest.status.finishedAt) : NaN;
  const recent = !opened && outcome && (outcome.tone === 'progress' || !(Date.now() - finished > HOUR));
  const form = <InventoryForm onSubmit={submit} message={uncertain ? message : ''}>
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
  return <section className="inventory-management inventory-power-control inventory-wipe-control" aria-label={label}>
    {open && <InventoryDraftGuard dirty={dirty} pending={pending} uncertain={false} />}
    <InventoryFormSurface open={open} title={W.title(server)} status={status} hint={opened ? undefined : hint} onDismiss={dismiss}
      trigger={opened ? undefined : <Button type="secondary" theme="outline" size="small" htmlType="button" disabled={!!block} aria-describedby={hint?.id} data-testid="fleet-plugin-wipe"
        onClick={() => { if (block) return; scope.current = new InventoryOperationScope(); setReason(''); setConfirming(false); setMessage(''); setOpen(true); }}>{label}</Button>}>
      {form}
    </InventoryFormSurface>
    {recent && latest && <span data-testid="fleet-plugin-wipe-outcome"><PowerOutcomeBadge outcome={outcome} prefix={label} /></span>}
  </section>;
}
