// Qualify: one dialog, from the Server page's action bar and the Servers
// list's row menu, that asks Fleet to qualify a server under its current
// plan. It reads what Fleet will check first and names everything in the way;
// only a server nothing blocks can be sent, with a reason and the server's
// name typed. It sends one DeviceCommissioning, once: see
// lib/commissioning.ts.

import { Alert, AlertDescription, AlertTitle } from '@datum-cloud/datum-ui/alert';
import { Button } from '@datum-cloud/datum-ui/button';
import { Checkbox } from '@datum-cloud/datum-ui/checkbox';
import { Dialog } from '@datum-cloud/datum-ui/dialog';
import { Input } from '@datum-cloud/datum-ui/input';
import { Label } from '@datum-cloud/datum-ui/label';
import { Textarea } from '@datum-cloud/datum-ui/textarea';
import { Text } from '@datum-cloud/datum-ui/typography';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useContext, useEffect, useId, useLayoutEffect, useRef, useState } from 'react';
import { INSTALL_SETTINGS_WORDS, PLAN_WORDS as P, QUALIFY_WORDS as Q } from '../../../shared/wording';
import { ApiError } from '../lib/api';
import {
  checkQualify, createCommissioning, fetchQualifyFacts, planDuration, QUALIFY_QUERY_KEY, qualifyUnavailable, reasonProblem, useQualifyPermission,
  type Finding, type QualifyCheck, type QualifyFacts,
} from '../lib/commissioning';
import { countedDisks, planOffer, usePlanDenied, type PlanOffer } from '../lib/commissioning-plan';
import { POWER_QUERY_KEY, powerSystem, useCaller } from '../lib/device-power';
import { displayLabel, labelWithModel } from '../lib/display-names';
import { fleetRefusal, readFailure } from '../lib/failure';
import { InventoryOperationContext, InventoryOperationGenerationContext, InventoryOperationInvalidated, InventoryOperationReadyContext, InventoryOperationScope } from '../lib/inventory-operation';
import { useInventoryRead } from '../lib/inventory-read';
import { OPERATIONS_QUERY_KEY, useDeviceOperation } from '../lib/operations';
import type { ServerStateView } from '../lib/server-status';
import type { Device } from '../../../shared/fleet-api';
import { CreatePlan } from './create-plan';
import { FactRows, type FactRow } from './fleet-ui';

/** The server the dialog is for: its Device, the incarnation the page read when it knows it, and the name the page shows. */
export interface QualifyTarget { device: string; uid?: string; label: string; /** What staff type to confirm, when it is shorter than the label. */ typedName?: string }

/**
 * Servers whose request was sent and never answered. The request may exist,
 * and a second one would qualify the server twice, so closing and reopening
 * the dialog does not offer it again; loading the page anew does.
 */
const unanswered = new Set<string>();
/** For tests: a fresh page. */
export const forgetUnanswered = () => unanswered.clear();

interface Failure { text: string; uncertain?: boolean }

function failureOf(error: unknown, sent: boolean): Failure {
  if (error instanceof InventoryOperationInvalidated) return error.dispatched ? { text: Q.outcome.unknown, uncertain: true } : { text: Q.outcome.sessionChanged };
  if (!sent) return { text: error instanceof ApiError && [401, 403].includes(error.status) ? Q.outcome.denied : Q.outcome.notSent };
  const refusal = fleetRefusal(error);
  if (refusal) return { text: Q.outcome.refusedBecause(refusal) };
  if (error instanceof ApiError && [401, 403].includes(error.status)) return { text: Q.outcome.denied };
  if (error instanceof ApiError && [400, 422].includes(error.status)) return { text: Q.outcome.refused };
  return { text: Q.outcome.unknown, uncertain: true };
}

function Findings({ items, testId }: { items: Finding[]; testId: string }) {
  return <ul className="list-disc space-y-1 pl-4" data-testid={testId}>{items.map(item => <li key={item.key} data-key={item.key}>{item.text}</li>)}</ul>;
}

// datum-ui's warning alert stays pale in the dark theme, where its muted description would not be readable.
const ON_WARNING = 'text-amber-700';

/** The server is wiped, and whether it has install settings could not be read. */
const wipeUnread = (check: QualifyCheck | undefined) => !!check?.unread.some(item => item.key === 'install-settings');

const gib = (value: number) => `${Math.round(value)}Gi`;

/** What the server is, as the page knows it: the BMC's reading first, as that is what a plan is checked against, then the sale record's. */
export function planFacts(device: Device, capacities: QualifyFacts['capacities']): FactRow[] {
  const F = Q.facts;
  const system = powerSystem(device);
  const records = capacities.value?.filter(item => item.spec.deviceRef?.name === device.metadata.name) ?? [];
  const hardware = records.length === 1 ? records[0].status?.hardware : undefined;
  // Fleet's inspection counts a drive only when it is present and has a capacity (Hardware in internal/redfish/hardware.go):
  // a BMC may also list empty USB entries, and a plan that counted them would fail the server.
  const sizes = countedDisks(device);
  const smallest = sizes.length ? gib(Math.floor(Math.min(...sizes) / 2 ** 30)) : undefined;
  const cores = system?.processors?.cores ?? hardware?.cpu?.cores;
  const interfaces = system?.networkInterfaces?.length ?? hardware?.interfaces?.length;
  const known = (value: string | undefined) => value ?? <Text size="sm" textColor="muted">{F.unknown}</Text>;
  return [
    { label: F.model, value: [device.spec.identity.manufacturer, device.spec.identity.model].filter(Boolean).join(' ') },
    { label: F.serial, value: known(device.spec.identity.serial) },
    { label: F.architecture, value: known(hardware?.cpu?.architecture) },
    { label: F.cores, value: known(cores ? String(cores) : undefined) },
    { label: F.memory, value: known(system?.memoryMiB ? gib(system.memoryMiB / 1024) : hardware?.memory?.capacity) },
    { label: F.disks, value: known(sizes.length ? F.disk(sizes.length, smallest) : hardware?.disks?.length ? F.disk(hardware.disks.length) : undefined) },
    { label: F.interfaces, value: known(interfaces ? String(interfaces) : undefined) },
  ];
}

export function QualifyDialog({ target, onClose, onDone }: {
  target: QualifyTarget | undefined;
  onClose: () => void;
  /** Says the request was accepted; its progress shows with the server's operations. */
  onDone?: (text: string) => void;
}) {
  const open = !!target;
  const client = useQueryClient();
  const session = useContext(InventoryOperationContext);
  const ready = useContext(InventoryOperationReadyContext);
  const generation = useContext(InventoryOperationGenerationContext);
  const read = useInventoryRead(() => fetchQualifyFacts(target!.device));
  const facts = useQuery({ queryKey: [...QUALIFY_QUERY_KEY, target?.device, target?.uid], queryFn: read, enabled: open, staleTime: 0, gcTime: 0, retry: false, refetchOnWindowFocus: false });
  const caller = useCaller(open);
  const scope = useRef(new InventoryOperationScope());
  const sending = useRef(false);
  const [reason, setReason] = useState('');
  const [typed, setTyped] = useState('');
  // Staff accept that the server's verified wipe stops counting.
  const [accepted, setAccepted] = useState(false);
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState<Failure>();
  // The offer the Create plan page opened with, while it is open.
  const [planning, setPlanning] = useState<PlanOffer>();
  const [planned, setPlanned] = useState(false);
  const ids = { reason: useId(), confirm: useId(), wipe: useId() };
  // Leaving the page or a new session ends a request in flight; the next Send starts its own scope.
  useEffect(() => () => scope.current.invalidate(), []);
  useLayoutEffect(() => { scope.current.invalidate(); }, [session, generation]);
  useLayoutEffect(() => {
    const invalidate = () => scope.current.invalidate();
    window.addEventListener('pagehide', invalidate);
    return () => window.removeEventListener('pagehide', invalidate);
  }, []);

  const key = target && `${target.device}/${target.uid ?? ''}`;
  const uncertain = !!key && unanswered.has(key);
  const label = target?.label ?? '';
  const typedName = target?.typedName ?? label;
  const reading = facts.isFetching && !busy;
  const check = facts.data && target ? checkQualify(target, facts.data) : undefined;
  const blockers: Finding[] = [
    ...(facts.error ? [{ key: 'unread', text: Q.blocked.unread(Q.reads.device, readFailure(facts.error).reason) }] : []),
    ...(check?.blockers ?? []),
    ...(caller.error ? [{ key: 'caller', text: Q.blocked.caller }] : []),
  ];
  const plan = check?.plan;
  const device = facts.data?.device.value ?? undefined;
  const lacksPlan = blockers.some(item => item.key === 'no-plan' || item.key === 'plan-ambiguous');
  const blocked = blockers.length > 0;
  // Anything else in the way, such as a caller nobody can name, comes first.
  const offer = facts.data && check && !uncertain && !caller.error ? planOffer(facts.data, check) : undefined;
  const planDenied = usePlanDenied(open && !!offer);
  const offerRefused = offer && (planDenied ?? offer.reason);
  const usable = !!check && !blocked && !uncertain;
  const tooLong = reason.trim() ? reasonProblem(reason) : undefined;
  const canSend = usable && !!plan && !!device && !!caller.data && ready && !reading && !busy && !reasonProblem(reason) && typed.trim() === typedName && (!check.endsWipe || accepted);

  const reset = () => { setReason(''); setTyped(''); setAccepted(false); setFailure(undefined); setPlanning(undefined); setPlanned(false); };
  const close = () => { if (busy) return; reset(); onClose(); };

  const send = async () => {
    if (!canSend || sending.current || !target || !plan || !caller.data) return;
    sending.current = true;
    scope.current = new InventoryOperationScope();
    const operation = scope.current.begin(session);
    setBusy(true); setFailure(undefined);
    try {
      // The records may have moved while the form was filled in: read them again, and send only what the page showed.
      const again = await facts.refetch();
      const now = again.data && !again.error ? checkQualify(target, again.data) : undefined;
      operation.assertCurrent();
      const same = now?.plan && now.plan.metadata.uid === plan.metadata.uid && now.plan.metadata.generation === plan.metadata.generation && !!now.endsWipe === !!check?.endsWipe && wipeUnread(now) === wipeUnread(check);
      if (!now || now.blockers.length || !same || !again.data?.device.value) { setFailure({ text: now ? Q.outcome.changed : Q.outcome.notSent }); return; }
      await createCommissioning(again.data.device.value, now.plan!, reason, caller.data, operation);
      reset();
      onDone?.(Q.outcome.requested(label));
      onClose();
    } catch (error) {
      const failed = failureOf(error, operation.sent);
      if (failed.uncertain && key) unanswered.add(key);
      setFailure(failed);
    } finally {
      sending.current = false;
      setBusy(false);
      if (operation.sent) for (const queryKey of [OPERATIONS_QUERY_KEY, POWER_QUERY_KEY]) void client.invalidateQueries({ queryKey });
    }
  };

  const expected = plan?.spec.content;
  return (
    <Dialog open={open} onOpenChange={(next) => !next && close()}>
      <Dialog.Content className="fleet-dialog w-full focus:ring-0 focus:outline-none sm:max-w-xl">
        {planning && target && device && facts.data ? <CreatePlan target={target} label={label} device={device} facts={facts.data} offer={planning} caller={caller.data} busy={busy} setBusy={setBusy}
          reread={async () => { const again = await facts.refetch(); return again.error ? undefined : again.data; }}
          onBack={() => { setPlanning(undefined); void facts.refetch(); }}
          onCreated={() => { setPlanning(undefined); setPlanned(true); void facts.refetch(); }} /> : <>
        <Dialog.Header title={Q.title(label)} description={plan ? Q.effect(planDuration(plan)) : Q.effectNoPlan} className="border-b" />
        <Dialog.Body className="space-y-0">
          <div className="space-y-4 px-5" data-testid="fleet-plugin-qualify-dialog" aria-busy={reading}>
            {!facts.data && !facts.error && <Text as="p" size="sm" textColor="muted" role="status">{Q.reading}</Text>}
            {planned && <Alert variant="success" data-testid="fleet-plugin-create-plan-done"><AlertDescription>{P.created}</AlertDescription></Alert>}
            {uncertain && <Alert variant="warning" data-testid="fleet-plugin-qualify-unanswered"><AlertDescription className={ON_WARNING}>{Q.outcome.unknown}</AlertDescription></Alert>}
            {!uncertain && failure && <Alert variant="destructive" data-testid="fleet-plugin-qualify-failure"><AlertDescription>{failure.text}</AlertDescription></Alert>}
            {blocked && !uncertain && <Alert variant="destructive">
              <AlertTitle>{Q.blockedTitle}</AlertTitle>
              <AlertDescription><Findings items={blockers} testId="fleet-plugin-qualify-blockers" /></AlertDescription>
            </Alert>}
            {lacksPlan && device && facts.data && <section aria-label={Q.facts.title} data-testid="fleet-plugin-qualify-facts">
              <Text as="h3" size="xs" weight="semibold" textColor="muted" className="mb-1 uppercase tracking-wide">{Q.facts.title}</Text>
              <FactRows rows={planFacts(device, facts.data.capacities)} />
            </section>}
            {offerRefused && !planned && <Text as="p" size="sm" textColor="muted" data-testid="fleet-plugin-create-plan-refused">{P.unavailable} {offerRefused}</Text>}
            {!!check?.waits.length && !uncertain && <Alert variant="warning">
              <AlertTitle>{Q.waitsTitle}</AlertTitle>
              <AlertDescription className={ON_WARNING}><Findings items={check.waits} testId="fleet-plugin-qualify-waits" /><p className="mt-1">{Q.waitsNote}</p></AlertDescription>
            </Alert>}
            {!!check?.unread.length && !uncertain && <Alert variant="warning">
              <AlertTitle>{Q.unreadTitle}</AlertTitle>
              <AlertDescription className={ON_WARNING}><Findings items={check.unread} testId="fleet-plugin-qualify-unread" /></AlertDescription>
            </Alert>}
            {usable && plan && expected && <>
              <FactRows testId="fleet-plugin-qualify-plan" rows={[
                { label: Q.plan, value: <span className="break-all">{plan.metadata.name}</span> },
                { label: Q.burnIn, value: planDuration(plan) },
                { label: Q.expects, value: Q.expectation({ architecture: expected.inspection.cpu.architecture, cores: expected.inspection.cpu.cores, memory: expected.inspection.memory.capacity, disks: expected.inspection.disks.count, minDisk: expected.inspection.disks.minCapacity, interfaces: expected.inspection.interfaces.count }) },
                ...(expected.firmware?.length ? [{ label: Q.firmware, value: expected.firmware.map(item => `${item.component} ${item.version}`).join(' · ') }] : []),
              ]} />
              {check.endsWipe && <>
                <Alert variant="warning" data-testid="fleet-plugin-qualify-wipe"><AlertDescription className={ON_WARNING}>{Q.endsWipe}</AlertDescription></Alert>
                <label htmlFor={ids.wipe} className="flex items-start gap-2 text-sm">
                  <Checkbox id={ids.wipe} checked={accepted} onCheckedChange={(next) => setAccepted(next === true)} disabled={busy} data-testid="fleet-plugin-qualify-wipe-confirm" />
                  <span>{INSTALL_SETTINGS_WORDS.wipeConfirm}</span>
                </label>
              </>}
              <div className="space-y-1">
                <Label htmlFor={ids.reason}>{Q.reason}</Label>
                <Textarea id={ids.reason} value={reason} onChange={(event) => setReason(event.target.value)} placeholder={Q.reasonPlaceholder} rows={2} required disabled={busy} aria-invalid={!!tooLong} aria-describedby={`${ids.reason}-hint`} data-testid="fleet-plugin-qualify-reason" />
                <Text as="p" id={`${ids.reason}-hint`} size="xs" textColor={tooLong ? 'destructive' : 'muted'}>{tooLong ?? Q.reasonHint}</Text>
              </div>
              <div className="space-y-1">
                <Label htmlFor={ids.confirm}>{Q.confirm(typedName)}</Label>
                <Input id={ids.confirm} value={typed} onChange={(event) => setTyped(event.target.value)} autoComplete="off" disabled={busy} data-testid="fleet-plugin-qualify-confirm" />
              </div>
              <Text as="p" size="xs" textColor="muted" data-testid="fleet-plugin-qualify-server">{Q.serverDecides(!expected.burnIn.method)}</Text>
            </>}
          </div>
        </Dialog.Body>
        <Dialog.Footer className="border-t">
          <Button type="quaternary" theme="outline" htmlType="button" onClick={close} disabled={busy}>{usable ? Q.cancel : Q.close}</Button>
          {blocked && !uncertain && <Button type="secondary" theme="outline" htmlType="button" onClick={() => { setFailure(undefined); if (caller.error) void caller.refetch(); void facts.refetch(); }} disabled={reading} loading={reading} data-testid="fleet-plugin-qualify-again">{Q.readAgain}</Button>}
          {offer && !planned && <Button type="primary" htmlType="button" onClick={() => { setFailure(undefined); setPlanning(offer); }} disabled={!!offerRefused || reading} data-testid="fleet-plugin-create-plan-open">{P.open}</Button>}
          {usable && <Button type="danger" htmlType="button" onClick={() => void send()} disabled={!canSend} loading={busy} data-testid="fleet-plugin-qualify-send">{busy ? Q.sending : !caller.data || !ready ? Q.checking : Q.send}</Button>}
        </Dialog.Footer></>}
      </Dialog.Content>
    </Dialog>
  );
}

/**
 * The Server page's Qualify button and its dialog. Hidden without the
 * permission, as Power is; disabled, with the reason as its tooltip and
 * accessible text, for a server Fleet's summary shows it cannot qualify now.
 */
export function QualifyControl({ device, state, machine, label }: { device: Device; state: ServerStateView; /** A Machine uses it, by the records. */ machine?: boolean; label: string }) {
  const permission = useQualifyPermission(true);
  const [target, setTarget] = useState<QualifyTarget>();
  const [result, setResult] = useState('');
  const hint = useId();
  // Custody names what runs before the next summary does.
  const running = useDeviceOperation(device);
  if (permission.data !== true || permission.error) return null;
  const reason = qualifyUnavailable(state, { lifecycle: device.spec.lifecycle, machine })?.reason ?? (running && Q.busy);
  return <>
    {/* The tooltip sits on the wrapper: a disabled button does not receive the pointer. */}
    <span title={reason} data-testid="fleet-plugin-qualify">
      <Button type="secondary" theme="outline" size="small" htmlType="button" disabled={!!reason} aria-describedby={reason && hint}
        onClick={() => { setResult(''); setTarget({ device: device.metadata.name, uid: device.metadata.uid, label: labelWithModel(device), typedName: displayLabel(device) }); }}>{label}</Button>
      {reason && <span id={hint} className="sr-only">{reason}</span>}
    </span>
    <QualifyDialog target={target} onClose={() => setTarget(undefined)} onDone={setResult} />
    <Text as="p" role="status" size="xs" textColor="muted" data-testid="fleet-plugin-qualify-result" className={result ? undefined : 'sr-only'}>{result}</Text>
  </>;
}
