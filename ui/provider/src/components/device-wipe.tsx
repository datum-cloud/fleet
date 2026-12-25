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

/**
 * The Wipe button and its dialog. Hidden without the wipe request operator
 * role; disabled, with the reason as its tooltip, when the server cannot be
 * wiped now. Wiping erases every drive, so the dialog asks again, naming the
 * server, before it sends.
 */
export function DeviceWipeControl({ device, label = 'Wipe' }: { device: Device; label?: string }) {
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
  const [open, setOpen] = useState(false);
  const [reason, setReason] = useState('');
  const [confirming, setConfirming] = useState(false);
  const [pending, setPending] = useState(false);
  const [message, setMessage] = useState('');
  // A create whose outcome is unknown may still land, and a second POST would be a second
  // request, so the control stays off until the page is opened again.
  const [uncertain, setUncertain] = useState(false);
  const hintID = useId();
  useEffect(() => () => scope.current.invalidate(), []);
  useLayoutEffect(() => {
    const invalidate = () => scope.current.invalidate();
    const visibility = () => { if (document.visibilityState === 'hidden') invalidate(); };
    window.addEventListener('pagehide', invalidate);
    document.addEventListener('visibilitychange', visibility);
    return () => { window.removeEventListener('pagehide', invalidate); document.removeEventListener('visibilitychange', visibility); };
  }, []);
  // A changed Device, session or generation ends the open request, so the confirmation never names a state the page no longer shows.
  useLayoutEffect(() => {
    scope.current.invalidate();
    setOpen(false); setReason(''); setConfirming(false);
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
    scope.current.invalidate(); setOpen(false); setReason(''); setConfirming(false);
  }
  async function send() {
    if (!caller.data || pending || block) return;
    const operation = scope.current.begin(session);
    setPending(true); setMessage('');
    try {
      await createWipeRequest(device, reason, caller.data, operation);
      setOpen(false); setReason(''); setConfirming(false); setMessage(W.requested);
    } catch (error) {
      const failure = failureMessage(error, operation.sent);
      setMessage(failure.message);
      if (failure.uncertain) { setUncertain(true); setConfirming(false); }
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
  const hint = block ? { id: hintID, text: block } : undefined;
  const status = <p role="status" className="inventory-management-status">{message}</p>;
  const latest = requests.data?.[0];
  const outcome = latest && wipeOutcome(latest);
  const finished = latest?.status?.finishedAt ? Date.parse(latest.status.finishedAt) : NaN;
  const recent = outcome && (outcome.tone === 'progress' || !(Date.now() - finished > HOUR));
  return <section className="inventory-management inventory-power-control inventory-wipe-control" aria-label={label}>
    {open && <InventoryDraftGuard dirty={dirty} pending={pending} uncertain={false} />}
    <InventoryFormSurface open={open} title={W.title(server)} status={status} hint={hint} onDismiss={dismiss}
      trigger={<Button type="secondary" theme="outline" size="small" htmlType="button" disabled={!!block} aria-describedby={hint?.id} data-testid="fleet-plugin-wipe"
        onClick={() => { if (block) return; scope.current = new InventoryOperationScope(); setReason(''); setConfirming(false); setMessage(''); setOpen(true); }}>{label}</Button>}>
      <InventoryForm onSubmit={submit} message={uncertain ? message : ''}>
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
      </InventoryForm>
    </InventoryFormSurface>
    {recent && latest && <span data-testid="fleet-plugin-wipe-outcome"><PowerOutcomeBadge outcome={outcome} prefix={label} /></span>}
  </section>;
}
