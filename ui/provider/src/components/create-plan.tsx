// Create plan: the Qualify dialog's second page, for a server that no usable
// plan selects. The values come from what the server reports; staff check and
// confirm them. It creates one DeviceCommissioningPlan and touches no server:
// see lib/commissioning-plan.ts.

import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { Button } from '@datum-cloud/datum-ui/button';
import { Checkbox } from '@datum-cloud/datum-ui/checkbox';
import { Dialog } from '@datum-cloud/datum-ui/dialog';
import { Input } from '@datum-cloud/datum-ui/input';
import { Label } from '@datum-cloud/datum-ui/label';
import { Text } from '@datum-cloud/datum-ui/typography';
import { useContext, useEffect, useId, useLayoutEffect, useRef, useState } from 'react';
import type { Device } from '../../../shared/fleet-api';
import { PLAN_WORDS as P, QUALIFY_WORDS as Q } from '../../../shared/wording';
import { ApiError } from '../lib/api';
import { checkQualify, type QualifyFacts } from '../lib/commissioning';
import { createPlan, newPlanName, planForm, planOffer, planProblems, planRequest, type PlanForm, type PlanOffer } from '../lib/commissioning-plan';
import type { Caller } from '../lib/device-power';
import { fleetRefusal } from '../lib/failure';
import { InventoryOperationContext, InventoryOperationGenerationContext, InventoryOperationInvalidated, InventoryOperationReadyContext, InventoryOperationScope } from '../lib/inventory-operation';
import { FieldSelect } from './field-select';
import { FactRows } from './fleet-ui';

const ARCHITECTURES = ['amd64', 'arm64'].map(value => ({ value, label: value }));
const NUMBERS: (keyof PlanForm)[] = ['cores', 'memory', 'disks', 'minDisk', 'interfaces', 'minutes'];

function failureOf(error: unknown, sent: boolean): string {
  if (error instanceof InventoryOperationInvalidated) return error.dispatched ? P.outcome.unknown : P.outcome.sessionChanged;
  const refusal = fleetRefusal(error);
  if (refusal) return P.outcome.refusedBecause(refusal);
  if (error instanceof ApiError && [401, 403].includes(error.status)) return P.outcome.denied;
  if (error instanceof ApiError && [400, 422].includes(error.status)) return P.outcome.refused;
  return sent ? P.outcome.unknown : P.outcome.notSent;
}

/** The dialog's content. `reread` reads the records again; `onCreated` returns to the Qualify page. */
export function CreatePlan({ target, label, device, facts, offer, caller, busy, setBusy, reread, onBack, onCreated }: {
  target: { uid?: string }; label: string; device: Device; facts: QualifyFacts; offer: PlanOffer; caller: Caller | undefined;
  /** Held by the dialog, which does not close while the plan is being created. */
  busy: boolean; setBusy: (busy: boolean) => void;
  reread: () => Promise<QualifyFacts | undefined>;
  onBack: () => void; onCreated: () => void;
}) {
  const session = useContext(InventoryOperationContext);
  const ready = useContext(InventoryOperationReadyContext);
  const generation = useContext(InventoryOperationGenerationContext);
  const scope = useRef(new InventoryOperationScope());
  const sending = useRef(false);
  const id = useId();
  // What the page shows, and the name, stay as they were when it opened: a second try sends the same plan.
  const [shown] = useState(offer);
  const [name] = useState(() => newPlanName(device));
  const [filled] = useState(() => planForm(device, facts));
  const [form, setForm] = useState<PlanForm>(filled.form);
  const [confirmed, setConfirmed] = useState(false);
  const [failure, setFailure] = useState<string>();
  useEffect(() => () => scope.current.invalidate(), []);
  useLayoutEffect(() => { scope.current.invalidate(); }, [session, generation]);
  useLayoutEffect(() => {
    const invalidate = () => scope.current.invalidate();
    window.addEventListener('pagehide', invalidate);
    return () => window.removeEventListener('pagehide', invalidate);
  }, []);

  const problems = planProblems(form);
  const valid = !Object.keys(problems).length;
  const canSend = valid && confirmed && !!caller && ready && !busy;
  // A value changed after the confirmation is not a confirmed one.
  const set = (key: keyof PlanForm, value: string) => { setForm(current => ({ ...current, [key]: value })); setConfirmed(false); };

  const send = async () => {
    if (!canSend || sending.current || !caller) return;
    sending.current = true;
    scope.current = new InventoryOperationScope();
    const operation = scope.current.begin(session);
    setBusy(true); setFailure(undefined);
    try {
      // Read again just before sending: another plan, or a qualification, may have arrived.
      const again = await reread();
      operation.assertCurrent();
      const now = again && planOffer(again, checkQualify(target, again));
      if (!again) { setFailure(P.outcome.notSent); return; }
      if (!now || now.reason || JSON.stringify(now) !== JSON.stringify(shown)) { setFailure(P.outcome.changed); return; }
      await createPlan(again.device.value!, again, planRequest(name, now, form, caller), operation);
      onCreated();
    } catch (error) {
      setFailure(failureOf(error, operation.sent));
    } finally {
      sending.current = false;
      setBusy(false);
    }
  };

  return <>
    <Dialog.Header title={P.title(label)} description={P.effect} className="border-b" />
    <Dialog.Body className="space-y-0">
      <div className="space-y-4 px-5" data-testid="fleet-plugin-create-plan" aria-busy={busy}>
        {failure && <Alert variant="destructive" data-testid="fleet-plugin-create-plan-failure"><AlertDescription>{failure}</AlertDescription></Alert>}
        <FactRows rows={[
          { label: P.applies, value: P.onlyThis },
          ...(shown.supersedes.length ? [{ label: P.replaces, value: <span className="break-all">{shown.supersedes.join(', ')}</span> }] : []),
          { label: P.image, value: <>{P.current}<span className="block break-all font-mono text-xs">{shown.digest}</span></> },
        ]} />
        <div className="grid gap-3 sm:grid-cols-2">
          <div className="space-y-1">
            <Label htmlFor={`${id}-architecture`}>{P.fields.architecture}</Label>
            <FieldSelect id={`${id}-architecture`} value={form.architecture} onValueChange={value => set('architecture', value)} options={ARCHITECTURES} placeholder={P.choose} required disabled={busy} />
          </div>
          {NUMBERS.map(key => {
            const problem = form[key].trim() ? problems[key] : undefined;
            const bmc = filled.differs[key];
            const hint = problem ?? (bmc && P.differs(bmc)) ?? (P.hints as Partial<Record<keyof PlanForm, string>>)[key];
            return <div key={key} className="space-y-1">
              <Label htmlFor={`${id}-${key}`}>{P.fields[key]}</Label>
              <Input id={`${id}-${key}`} value={form[key]} onChange={event => set(key, event.target.value)} autoComplete="off" required disabled={busy} aria-invalid={!!problem} aria-describedby={hint ? `${id}-${key}-hint` : undefined} />
              {hint && <Text as="p" id={`${id}-${key}-hint`} size="xs" textColor={problem ? 'destructive' : 'muted'}>{hint}</Text>}
            </div>;
          })}
        </div>
        <label htmlFor={`${id}-confirm`} className="flex items-start gap-2 text-sm">
          <Checkbox id={`${id}-confirm`} checked={confirmed} disabled={!valid || busy} onCheckedChange={next => setConfirmed(next === true)} data-testid="fleet-plugin-create-plan-confirm" />
          <span>{P.confirm}</span>
        </label>
      </div>
    </Dialog.Body>
    <Dialog.Footer className="border-t">
      <Button type="quaternary" theme="outline" htmlType="button" onClick={onBack} disabled={busy}>{P.back}</Button>
      <Button type="primary" htmlType="button" onClick={() => void send()} disabled={!canSend} loading={busy} data-testid="fleet-plugin-create-plan-send">{busy ? P.sending : !ready ? Q.checking : P.send}</Button>
    </Dialog.Footer>
  </>;
}
