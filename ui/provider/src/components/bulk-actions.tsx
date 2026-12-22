// Bulk actions on the Servers list (proposal slice P3, D15 A; frames
// "Proposal — Servers list · bulk action (confirm)" and "(partial failure)").
// The selection bar offers the actions; the dialog runs preflight before any
// write (Will change / Already done / Skipped, then a server-side dry run for
// the impact), asks for a reason and, for destructive actions, the typed
// count; the results panel lists the outcome failed first. The batch runs
// in the browser; see lib/bulk.ts.

import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { Button } from '@datum-cloud/datum-ui/button';
import { Dialog } from '@datum-cloud/datum-ui/dialog';
import { DropdownMenu, DropdownMenuContent, DropdownMenuGroup, DropdownMenuItem, DropdownMenuLabel, DropdownMenuSeparator, DropdownMenuTrigger } from '@datum-cloud/datum-ui/dropdown';
import { Input } from '@datum-cloud/datum-ui/input';
import { Label } from '@datum-cloud/datum-ui/label';
import { Textarea } from '@datum-cloud/datum-ui/textarea';
import { Text } from '@datum-cloud/datum-ui/typography';
import { useQuery } from '@tanstack/react-query';
import { ChevronDown } from 'lucide-react';
import { useCallback, useEffect, useId, useMemo, useState, useSyncExternalStore } from 'react';
import { Link } from 'react-router';
import type { PowerAction } from '../../../shared/fleet-api';
import { BULK_WORDS as B, INSTALL_SETTINGS_WORDS, SALE_WORDS as S } from '../../../shared/wording';
import { PLUGIN_ID, PROVIDER_PROJECT, fetchMachineCapacities, fetchMachineOfferings } from '../lib/api';
import {
  actionWord, countStates, isSaleAction, mergeRetry, needsTypedCount, powerPreflight, recheckUnknown, resultsFailedFirst, runBatch, salePreflight, startBatch,
  type Batch, type BatchItem, type BulkAction, type BulkTarget, type PowerReading, type PreflightItem,
} from '../lib/bulk';
import { powerWriter, saleImpact, saleWriter, type BulkWriter } from '../lib/bulk-writers';
import { POOL_PATTERN, registrationLocations } from '../lib/capacity-registration';
import { POWER_ACTIONS, fetchCaller, fetchCustody, fetchPowerOperations } from '../lib/device-power';
import { displayLabel } from '../lib/display-names';
import { lacksInstall } from '../lib/install-settings';
import { INVENTORY_NAMESPACE } from '../lib/inventory-namespace';
import { choiceProblem, fetchCleaningPolicies, newRequestId, refusalOf, type SaleChoice } from '../lib/sale-settings';
import type { MachineCapacity } from '../types';
import { FieldSelect } from './field-select';
import { CountChipGroup, Panel, Pill, type Count, type Tone } from './fleet-ui';

// ---- The selection bar ----

export interface BulkGroup { id: string; title: string; keys: string[] }

/** Why each action cannot run for this staff member now; absent when it can. */
export type BulkBlocks = Partial<Record<'all' | 'sale' | 'power', string>>;

const LATER = ['qualify', 'retryDiscovery', 'retire'] as const;

/** One Actions menu item; `action` is absent for an action whose slice is not built yet. */
interface BulkMenuItem { key: string; action?: BulkAction; label: string; reason?: string; testId: string }

/** The staff menu's power actions; GracefulRestart is a customer restart's, so the menu has no word for it. */
const STAFF_POWER = POWER_ACTIONS.filter((action): action is keyof typeof B.menu.power => action in B.menu.power);

/**
 * "20 selected · EXC1 › A01", Clear, and one Actions menu grouped Sale,
 * Power and Lifecycle. An action this staff member cannot run is listed
 * disabled with its reason under it, as in a row's menu; Qualify, Retry
 * discovery and Retire are disabled with the slice that brings them.
 * Grouped, "Select group" lists the groups: a group header is the group's
 * open-and-close button, so it cannot hold a second control.
 */
export function BulkBar({ count, scope, onClear, onAction, blocks, groups, onSelectGroup }: {
  count: number;
  scope?: string;
  onClear: () => void;
  onAction: (action: BulkAction) => void;
  blocks: BulkBlocks;
  groups?: BulkGroup[];
  onSelectGroup: (group: BulkGroup) => void;
}) {
  const none = count === 0;
  const menu: { id: keyof typeof B.menu.groups; items: BulkMenuItem[] }[] = [
    { id: 'sale', items: (['putUp', 'takeOff'] as const).map((action) => ({ key: action, action, label: B.actions[action], reason: blocks.all ?? blocks.sale, testId: `fleet-plugin-bulk-${action}` })) },
    { id: 'power', items: STAFF_POWER.map((action) => ({ key: action, action, label: B.menu.power[action], reason: blocks.all ?? blocks.power, testId: `fleet-plugin-bulk-power-${action}` })) },
    { id: 'lifecycle', items: LATER.map((later) => ({ key: later, label: B.actions[later], reason: B.later[later], testId: `fleet-plugin-bulk-${later}` })) },
  ];
  return (
    <div role="toolbar" aria-label={B.selected(count)} className="flex flex-wrap items-center gap-2 rounded-md border bg-muted/40 px-3 py-1.5" data-testid="fleet-plugin-bulk-bar" data-count={count}>
      <Text size="sm" weight="semibold" data-testid="fleet-plugin-bulk-count">{B.selected(count)}{scope && <Text as="span" size="sm" textColor="muted" weight="normal"> · {scope}</Text>}</Text>
      {!none && <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link" onClick={onClear}>{B.clear}</Button>}
      {groups && groups.length > 0 && (
        <DropdownMenu modal={false}>
          <DropdownMenuTrigger asChild>
            <Button type="secondary" theme="outline" size="small" htmlType="button" icon={<ChevronDown size={14} aria-hidden="true" />} iconPosition="right" data-testid="fleet-plugin-bulk-select-group">{B.selectGroup}</Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="start" className="fleet-row-menu">
            {groups.map((group) => <DropdownMenuItem key={group.id} className="fleet-row-menu-item" onSelect={() => onSelectGroup(group)}>{B.selectGroupItem(group.title, group.keys.length)}</DropdownMenuItem>)}
          </DropdownMenuContent>
        </DropdownMenu>
      )}
      <DropdownMenu modal={false}>
        <DropdownMenuTrigger asChild>
          <Button type="secondary" theme="outline" size="small" htmlType="button" className="ml-auto" disabled={none} title={blocks.all} icon={<ChevronDown size={14} aria-hidden="true" />} iconPosition="right" data-testid="fleet-plugin-bulk-actions">{B.menu.trigger(count)}</Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end" className="fleet-row-menu">
          {menu.map((group, index) => (
            <DropdownMenuGroup key={group.id} aria-labelledby={`fleet-plugin-bulk-menu-${group.id}`}>
              {index > 0 && <DropdownMenuSeparator />}
              <DropdownMenuLabel id={`fleet-plugin-bulk-menu-${group.id}`} className="text-xs text-muted-foreground">{B.menu.groups[group.id]}</DropdownMenuLabel>
              {group.items.map((item) => (
                <DropdownMenuItem key={item.key} disabled={!!item.reason || !item.action} onSelect={() => item.action && onAction(item.action)} className="fleet-row-menu-item" aria-description={item.reason} data-testid={item.testId}>
                  <span>{item.label}</span>
                  {item.reason && <span className="fleet-row-menu-reason">{item.reason}</span>}
                </DropdownMenuItem>
              ))}
            </DropdownMenuGroup>
          ))}
        </DropdownMenuContent>
      </DropdownMenu>
    </div>
  );
}

// ---- The dialog ----

const STATE_TONE: Record<PreflightItem['state'], Tone> = { change: 'ok', done: 'unknown', skip: 'attention' };
const NEW_POOL = '+new';

interface Checked {
  key: string;
  items: PreflightItem[];
  impact: string[];
  /** False when the API refused the change-reason annotation and the check passed without it. */
  withReason: boolean;
}

/** The page's handle on a started batch: the writer it runs with, and the batch it retries when Retry failed started it. */
export interface BulkStart { batch: Batch; writer: BulkWriter; retryOf?: string }

export function BulkDialog({ action, targets, onClose, onStart, retryOf }: {
  action: BulkAction | undefined;
  targets: BulkTarget[];
  onClose: () => void;
  onStart: (start: BulkStart) => void;
  /** The request ID of the batch whose failed servers this retries: its outcome folds into that batch. */
  retryOf?: string;
}) {
  const open = !!action;
  const sale = !!action && isSaleAction(action);
  const putUp = action === 'putUp';
  const power = !!action && !isSaleAction(action);
  const word = action ? actionWord(action) : '';
  const ids = { reason: useId(), typed: useId(), newPool: useId() };

  // Fresh per dialog: a new dialog is a new request.
  const [requestId, setRequestId] = useState(() => newRequestId());
  const [reason, setReason] = useState('');
  const [typed, setTyped] = useState('');
  const [pool, setPool] = useState<string>();
  const [newPool, setNewPool] = useState('');
  const [location, setLocation] = useState<string>();
  const [cleaning, setCleaning] = useState<string>();
  const [checked, setChecked] = useState<Checked>();
  const [checking, setChecking] = useState(false);
  useEffect(() => { if (open) { setRequestId(newRequestId()); setReason(''); setTyped(''); setPool(undefined); setNewPool(''); setLocation(undefined); setCleaning(undefined); setChecked(undefined); } }, [open, action]);

  const capacities = useQuery({ queryKey: [PLUGIN_ID, 'machinecapacities', PROVIDER_PROJECT], queryFn: fetchMachineCapacities, enabled: putUp, retry: false });
  const locations = useQuery({ queryKey: [PLUGIN_ID, 'provider-locations'], queryFn: registrationLocations, enabled: putUp, retry: false });
  const policies = useQuery({ queryKey: [PLUGIN_ID, 'cleaningpolicies', INVENTORY_NAMESPACE], queryFn: () => fetchCleaningPolicies(INVENTORY_NAMESPACE), enabled: putUp, retry: false });
  const offerings = useQuery({ queryKey: [PLUGIN_ID, 'machineofferings', PROVIDER_PROJECT], queryFn: fetchMachineOfferings, enabled: sale, retry: false });
  const caller = useQuery({ queryKey: [PLUGIN_ID, 'caller'], queryFn: fetchCaller, enabled: power, staleTime: Infinity, retry: false });
  // Power preflight reads each Device's custody and operations, as the Device page does, before anything is offered.
  const deviceKeys = targets.map((target) => target.key).join('|');
  const readings = useQuery({
    queryKey: [PLUGIN_ID, 'bulk-power-readings', deviceKeys],
    enabled: power,
    staleTime: 0,
    gcTime: 0,
    retry: false,
    queryFn: async () => {
      const out = new Map<string, PowerReading>();
      await Promise.all(targets.map(async (target) => {
        if (!target.device) return;
        try { out.set(target.key, { custody: await fetchCustody(target.device), operations: await fetchPowerOperations(target.device) }); } catch { out.set(target.key, { failed: true }); }
      }));
      return out;
    },
  });

  const pools = useMemo(() => [...new Set((capacities.data ?? []).filter((item) => item.namespace === INVENTORY_NAMESPACE).map((item) => item.pool).filter((name): name is string => !!name))].sort(), [capacities.data]);
  const usable = locations.data ?? [];
  const policyNames = policies.data ?? [];
  const poolChoice = pool ?? (pools.length === 1 ? pools[0] : '');
  const chosenPool = poolChoice === NEW_POOL ? newPool.trim() : poolChoice;
  const chosenLocation = location ?? (usable.length === 1 ? usable[0].metadata.name : '');
  const chosenCleaning = cleaning ?? (policyNames.length === 1 ? policyNames[0] : '');
  const choice: SaleChoice = { pool: chosenPool, location: chosenLocation, cleaningPolicy: chosenCleaning, reason };

  const local: PreflightItem[] | undefined = !action ? undefined
    : isSaleAction(action) ? salePreflight(action, targets)
      : readings.data ? powerPreflight(action as PowerAction, targets, readings.data) : undefined;
  const key = JSON.stringify([action, requestId, choice, deviceKeys]);
  const fresh = checked?.key === key;
  const items = fresh ? checked.items : local;
  const counts = countStates(items ?? []);
  const changing = counts.change ?? 0;
  const problem = !action ? undefined : isSaleAction(action) ? choiceProblem(action, choice) : !reason.trim() ? S.reasonHint : undefined;
  const reading = (putUp && (locations.isPending || policies.isPending || capacities.isPending)) || (power && (readings.isPending || caller.isPending));
  const blocked = power && caller.isError ? B.permission.power : undefined;

  const writer = (withReason = true): BulkWriter | undefined => !action ? undefined : isSaleAction(action) ? saleWriter(action, choice, requestId, withReason) : caller.data ? powerWriter(action, reason, requestId, caller.data, withReason) : undefined;

  // The dry run: each server that would change is sent with dryRun=All. A refusal moves it to Skipped with the API's words.
  const dryRunAll = async (run: BulkWriter, items: PreflightItem[]) => {
    const out: PreflightItem[] = [];
    const pairs: { before: MachineCapacity; after: MachineCapacity }[] = [];
    let reasonRefused = false;
    const queue = [...items];
    const worker = async () => {
      for (let item = queue.shift(); item; item = queue.shift()) {
        if (item.state !== 'change') { out.push(item); continue; }
        try {
          const after = await run.write(item.target, true);
          if (item.target.capacity && after) pairs.push({ before: item.target.capacity, after: after as MachineCapacity });
          out.push(item);
        } catch (error) {
          const refusal = refusalOf(error, requestId);
          if (refusal.kind === 'reason') reasonRefused = true;
          out.push({ target: item.target, state: 'skip', reason: refusal.kind === 'unknown' ? B.preflight.unknownInCheck : B.preflight.refusedInCheck(refusal.text) });
        }
      }
    };
    await Promise.all(Array.from({ length: 4 }, worker));
    return { out, pairs, reasonRefused };
  };
  const check = async () => {
    const run = writer();
    if (!local || !run) return;
    setChecking(true);
    let withReason = true;
    let result = await dryRunAll(run, local);
    // The API refuses the reason annotation (registration admission before fleet#441): check the change alone, and say so.
    if (result.reasonRefused) { withReason = false; result = await dryRunAll(writer(false)!, local); }
    const { out, pairs } = result;
    const order = new Map(local.map((item, index) => [item.target.key, index]));
    out.sort((a, b) => order.get(a.target.key)! - order.get(b.target.key)!);
    const willChange = out.filter((item) => item.state === 'change').length;
    const impact = sale ? (offerings.data ? saleImpact(pairs, offerings.data) : [S.offeringsUnread]) : [B.preflight.power(willChange)];
    setChecked({ key, items: out, impact, withReason });
    setChecking(false);
  };

  const typedOk = !action || !needsTypedCount(action) || typed.trim() === String(changing);
  const canRun = fresh && changing > 0 && !problem && typedOk && !checking;
  const start = () => {
    const run = writer(checked?.withReason ?? true);
    if (!action || !checked || !run) return;
    onStart({ batch: startBatch({ requestId, action, reason: reason.trim(), ...(putUp && { pool: chosenPool }), preflight: checked.items }), writer: run, ...(retryOf && { retryOf }) });
    onClose();
  };

  // Take off sale never evicts: name the customers who keep running.
  const keepRunning = action === 'takeOff' ? Object.entries(Object.groupBy((items ?? []).filter((item) => item.state === 'change' && item.target.customer), (item) => item.target.customer!)) : [];
  const inUse = keepRunning.reduce((sum, [, list]) => sum + (list?.length ?? 0), 0);
  // Never a block: bare hardware is a real choice.
  const noInstall = putUp ? (items ?? []).filter((item) => item.state === 'change' && item.target.capacity && lacksInstall(item.target.capacity)).map((item) => item.target.label) : [];
  const poolOptions = [...pools.map((name) => ({ value: name, label: name })), { value: NEW_POOL, label: S.poolNew }];
  const box = (state: PreflightItem['state'], label: string) => {
    const list = (items ?? []).filter((item) => item.state === state);
    return (
      <div className="flex min-w-0 flex-1 flex-col gap-1 rounded-md border p-2" data-testid={`fleet-plugin-bulk-preflight-${state}`} data-count={list.length}>
        <span className="flex items-center gap-2"><Text size="lg" weight="semibold">{list.length.toLocaleString('en-US')}</Text><Pill tone={STATE_TONE[state]}>{label}</Pill></span>
        {state !== 'change' && list.slice(0, 4).map((item) => <Text key={item.target.key} size="xs" textColor="muted" className="truncate" title={item.reason}>{item.target.label}: {item.reason}</Text>)}
        {state !== 'change' && list.length > 4 && <Text size="xs" textColor="muted">+{(list.length - 4).toLocaleString('en-US')}</Text>}
      </div>
    );
  };

  return (
    <Dialog open={open} onOpenChange={(next) => !next && onClose()}>
      <Dialog.Content className="fleet-dialog w-full focus:outline-none sm:max-w-2xl">
        <Dialog.Header title={B.title(word, targets.length)} description={putUp ? B.intro.putUp : action === 'takeOff' ? B.intro.takeOff : B.intro.power} className="border-b" />
        <Dialog.Body className="space-y-0">
          <div className="space-y-3 px-5" data-testid="fleet-plugin-bulk-dialog" data-action={action}>
            {blocked && <Alert variant="destructive"><AlertDescription>{blocked}</AlertDescription></Alert>}
            {putUp && (<>
              <div className="grid gap-3 lg:grid-cols-3">
                <Label className="flex flex-col items-stretch gap-1">{S.pool}<FieldSelect required value={poolChoice} onValueChange={setPool} placeholder={S.choose(S.pool)} options={poolOptions} disabled={reading} /></Label>
                <Label className="flex flex-col items-stretch gap-1">{S.location}<FieldSelect required value={chosenLocation} onValueChange={setLocation} placeholder={S.choose(S.location)} disabled={reading} options={usable.map((item) => ({ value: item.metadata.name, label: displayLabel(item) }))} /></Label>
                <Label className="flex flex-col items-stretch gap-1">{S.cleaning}<FieldSelect required value={chosenCleaning} onValueChange={setCleaning} placeholder={S.choose(S.cleaning)} disabled={reading} options={policyNames.map((name) => ({ value: name, label: name }))} /></Label>
              </div>
                {poolChoice === NEW_POOL && (
                  <div className="space-y-1">
                    <Label htmlFor={ids.newPool}>{S.poolNewName}</Label>
                    <Input id={ids.newPool} value={newPool} onChange={(event) => setNewPool(event.target.value)} autoComplete="off" />
                    {!!chosenPool && POOL_PATTERN.test(chosenPool) && !pools.includes(chosenPool) && <Text as="p" size="xs" className="text-amber-700">{S.poolNewWarning(chosenPool)}</Text>}
                  </div>
                )}
            </>)}
            <section aria-label={B.preflight.title} className="space-y-2" data-testid="fleet-plugin-bulk-preflight" data-fresh={fresh}>
              <Text as="h3" size="xs" weight="semibold" textColor="muted" className="uppercase tracking-wide">{B.preflight.title}</Text>
              {!items ? <Text as="p" size="sm" textColor="muted">{B.preflight.reading}</Text> : (
                <div className="flex flex-col gap-2 sm:flex-row">{box('change', B.preflight.change)}{box('done', B.preflight.done)}{box('skip', B.preflight.skip)}</div>
              )}
              {noInstall.length > 0 && <Alert variant="warning" data-testid="fleet-plugin-bulk-no-install"><AlertDescription>{INSTALL_SETTINGS_WORDS.warningBulk(noInstall.length, [...noInstall.slice(0, 4), ...(noInstall.length > 4 ? [INSTALL_SETTINGS_WORDS.more(noInstall.length - 4)] : [])].join(', '))}</AlertDescription></Alert>}
              {inUse > 0 && (
                <div data-testid="fleet-plugin-bulk-keep-running">
                  <Text as="p" size="sm">{B.preflight.keepRunning(inUse)}</Text>
                  <ul className="flex flex-wrap gap-x-3">{keepRunning.map(([customer, list]) => <li key={customer}><Text size="sm" textColor="muted">{B.preflight.customer(customer, list?.length ?? 0)}</Text></li>)}</ul>
                </div>
              )}
              {fresh && (
                <div className="space-y-1 rounded-md bg-muted/40 p-2" data-testid="fleet-plugin-bulk-impact">
                  <Text as="p" size="xs" weight="semibold">{B.preflight.impact}</Text>
                  {checked.impact.map((line) => <Text as="p" size="sm" key={line}>{line}</Text>)}
                  <Text as="p" size="xs" textColor="muted">{B.preflight.checked}</Text>
                </div>
              )}
              {fresh && !checked.withReason && <Alert variant="warning" data-testid="fleet-plugin-bulk-no-reason"><AlertDescription>{B.preflight.reasonNotRecorded}</AlertDescription></Alert>}
              {checked && !fresh && <Text as="p" size="sm" className="text-amber-700">{B.preflight.stale}</Text>}
            </section>
            <div className="space-y-1">
              <Label htmlFor={ids.reason}>{B.reason}</Label>
              <Textarea id={ids.reason} value={reason} onChange={(event) => setReason(event.target.value)} rows={2} required aria-describedby={`${ids.reason}-hint`} data-testid="fleet-plugin-bulk-reason" />
              <Text as="p" id={`${ids.reason}-hint`} size="xs" textColor="muted">{B.reasonHint}</Text>
            </div>
            {fresh && changing > 0 && action && needsTypedCount(action) && (
              <div className="space-y-1">
                <Label htmlFor={ids.typed}>{B.typeCount(changing)}</Label>
                <Input id={ids.typed} value={typed} onChange={(event) => setTyped(event.target.value)} inputMode="numeric" autoComplete="off" className="w-28" data-testid="fleet-plugin-bulk-typed" />
              </div>
            )}
            {fresh && changing === 0 && <Text as="p" size="sm" data-testid="fleet-plugin-bulk-nothing">{B.nothingToDo}</Text>}
            <Text as="p" size="xs" textColor="muted" data-testid="fleet-plugin-bulk-request">{B.request(requestId, changing)}</Text>
          </div>
        </Dialog.Body>
        <Dialog.Footer className="border-t">
          <Button type="quaternary" theme="outline" htmlType="button" onClick={onClose}>{B.cancel}</Button>
          {!fresh ? (
            <Button type="primary" htmlType="button" onClick={() => void check()} disabled={reading || !!blocked || !!problem || checking || !local} loading={checking} title={problem} data-testid="fleet-plugin-bulk-check">
              {checking ? B.preflight.checking : B.preflight.check}
            </Button>
          ) : (
            <Button type="primary" htmlType="button" onClick={start} disabled={!canRun} data-testid="fleet-plugin-bulk-run">{checked.withReason ? B.run(word, changing) : B.runWithoutReason(word, changing)}</Button>
          )}
        </Dialog.Footer>
      </Dialog.Content>
    </Dialog>
  );
}

// ---- Results ----

const RESULT_TONE: Record<BatchItem['state'], Tone> = { done: 'ok', failed: 'fault', unknown: 'unknown', skipped: 'attention', queued: 'unknown', sent: 'info' };
const RESULT_WORD: Record<BatchItem['state'], string> = { done: B.results.done, failed: B.results.failed, unknown: B.results.unknown, skipped: B.results.skipped, queued: B.results.queued, sent: B.results.sent };

/**
 * The batch's results in the page, failed first (cloud-portal's bulk summary
 * pattern). Done servers fold into one line. Retry failed runs preflight
 * again on the failed servers only; Select failed puts the failed and
 * unknown back in the selection; Check unknown re-reads the unknown.
 */
export function BulkResults({ batch, serverHref, onRetryFailed, onSelectFailed, onCheckUnknown, onDismiss, checking }: {
  batch: Batch;
  serverHref: (target: BulkTarget) => string | undefined;
  onRetryFailed: () => void;
  onSelectFailed: () => void;
  onCheckUnknown: () => void;
  onDismiss: () => void;
  checking?: boolean;
}) {
  const counts = countStates(batch.items);
  const chips: Count[] = (['done', 'failed', 'unknown', 'skipped'] as const).map((state) => ({ key: state, count: counts[state] ?? 0, word: RESULT_WORD[state], tone: RESULT_TONE[state] }));
  const listed = resultsFailedFirst(batch.items).filter((item) => item.state !== 'done');
  const word = actionWord(batch.action);
  return (
    <Panel
      title={B.results.title(word, batch.items.length)}
      count={<Pill tone={batch.finished ? 'unknown' : 'info'} testId="fleet-plugin-bulk-status">{batch.finished ? B.results.finished : B.results.running}</Pill>}
      aside={<Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link" onClick={onDismiss} disabled={!batch.finished}>{B.results.dismiss}</Button>}
      testId="fleet-plugin-bulk-results">
      <div className="flex flex-col gap-2">
        <Text as="p" size="xs" textColor="muted" data-testid="fleet-plugin-bulk-meta">{B.results.meta(batch.requestId, batch.reason)}{batch.pool && ` · ${S.pool} ${batch.pool}`}{[...new Set(batch.items.flatMap((item) => item.requestId ? [item.requestId] : []))].map((id) => ` · ${B.results.retried(id)}`).join('')}</Text>
        <CountChipGroup items={chips} keepZero={['done', 'failed', 'unknown', 'skipped']} />
        <Text as="p" size="xs" textColor="muted">{batch.finished ? B.results.noRollback : B.results.tabNote}</Text>
        {listed.length > 0 && (
          <ul className="divide-y rounded-md border" aria-label={B.results.failedFirst} data-testid="fleet-plugin-bulk-result-list">
            {listed.map((item) => {
              const href = serverHref(item.target);
              return (
                <li key={item.target.key} className="flex flex-wrap items-center gap-2 px-2 py-1" data-state={item.state} data-key={item.target.key}>
                  <Pill tone={RESULT_TONE[item.state]}>{RESULT_WORD[item.state]}</Pill>
                  {href ? <Link to={href} className="fleet-link text-sm">{item.target.label}</Link> : <Text size="sm">{item.target.label}</Text>}
                  {item.message && <Text size="xs" textColor="muted" className="min-w-0">{item.message}</Text>}
                </li>
              );
            })}
          </ul>
        )}
        {(counts.done ?? 0) > 0 && <Text as="p" size="sm" data-testid="fleet-plugin-bulk-done"><Pill tone="ok">{B.results.done}</Pill> {B.results.doneCount(counts.done)}</Text>}
        {batch.finished && (
          <div className="flex flex-wrap items-center gap-2">
            {(counts.failed ?? 0) > 0 && <Button type="primary" size="small" htmlType="button" onClick={onRetryFailed} disabled={checking} data-testid="fleet-plugin-bulk-retry">{B.results.retryFailed(counts.failed)}</Button>}
            {(counts.failed ?? 0) + (counts.unknown ?? 0) > 0 && <Button type="secondary" theme="outline" size="small" htmlType="button" onClick={onSelectFailed} data-testid="fleet-plugin-bulk-select-failed">{B.results.selectFailed}</Button>}
            {(counts.unknown ?? 0) > 0 && <Button type="secondary" theme="outline" size="small" htmlType="button" onClick={onCheckUnknown} loading={checking} data-testid="fleet-plugin-bulk-check-unknown">{B.results.checkUnknown}</Button>}
            {(counts.failed ?? 0) > 0 && <Text size="xs" textColor="muted">{B.results.retryNote}</Text>}
          </div>
        )}
      </div>
    </Panel>
  );
}

// ---- The run ----

/**
 * Where a started batch is tracked. Today the page's results panel (D15 A).
 * When plugins can use the host's task queue (staff-portal#944,
 * portal-plugin-sdk#33, slice 19), call useTaskQueue().enqueue here with the
 * batch's title and its progress, and keep the panel as the detail view.
 */
function trackBatch(_batch: Batch) {
  // Seam for the host task queue; nothing to do until the SDK offers it.
}

/**
 * The batch lives outside the page, so leaving All servers and coming back
 * mid-run keeps its progress and its Unknown servers in view; the writes go
 * on in this tab either way. One batch at a time: a second start while one
 * runs is ignored, and updates from a run that is no longer current are
 * dropped. Each server keeps the writer that last wrote it, so Check unknown
 * re-reads it under the right request ID after a retry.
 */
interface BulkState { batch?: Batch; running: boolean; checking: boolean }
let state: BulkState = { running: false, checking: false };
let run = 0;
const writers = new Map<string, BulkWriter>();
const listeners = new Set<() => void>();
const publish = (next: Partial<BulkState>) => { state = { ...state, ...next }; listeners.forEach((listener) => listener()); };
const subscribe = (listener: () => void) => { listeners.add(listener); return () => { listeners.delete(listener); }; };
const snapshot = () => state;

/** Leaving or reloading the tab mid-run stops the servers not yet sent (D15 A): the browser asks first. */
function warnOnLeave(event: BeforeUnloadEvent) { event.preventDefault(); event.returnValue = B.results.leaveWarning; }

async function startRun(start: BulkStart, onSettled: () => void) {
  if (state.running || state.checking) return;
  const token = ++run;
  const base = state.batch;
  // Retry failed, and only Retry failed, folds its outcome into the batch it retries: the same action on that batch's failed servers.
  const retry = !!base && base.finished && start.retryOf === base.requestId && start.batch.action === base.action
    && start.batch.items.every((item) => base.items.some((existing) => existing.target.key === item.target.key && existing.state === 'failed'));
  if (!retry) writers.clear();
  for (const item of start.batch.items) if (item.state === 'queued') writers.set(item.target.key, start.writer);
  const shown = (current: Batch) => retry ? mergeRetry(base!, current) : current;
  publish({ batch: shown(start.batch), running: true });
  trackBatch(start.batch);
  window.addEventListener('beforeunload', warnOnLeave);
  try {
    await runBatch(start.batch, (target) => start.writer.write(target, false), (current) => { if (token === run) publish({ batch: shown(current) }); });
  } finally {
    window.removeEventListener('beforeunload', warnOnLeave);
    if (token === run) publish({ running: false });
    onSettled();
  }
}

async function checkRun(onSettled: () => void) {
  const batch = state.batch;
  if (!batch || state.running || state.checking) return;
  const token = run;
  publish({ checking: true });
  try {
    await recheckUnknown(batch, async (item) => writers.get(item.target.key)?.applied(item.target), (current) => { if (token === run) publish({ batch: current }); });
  } finally {
    publish({ checking: false });
    onSettled();
  }
}

/** The batch for the page: start, check unknown, dismiss, and whether a new one may start (and why not). */
export function useBulkRun(onSettled: () => void) {
  const current = useSyncExternalStore(subscribe, snapshot, snapshot);
  const unknown = current.batch?.items.some((item) => item.state === 'unknown') ?? false;
  return {
    batch: current.batch,
    running: current.running,
    checking: current.checking,
    /** Why a new batch from the bar cannot start now: one is running, or the last one still has Unknown servers. */
    blocked: current.running ? B.results.runningBlock : unknown ? B.results.unknownBlock : undefined,
    start: useCallback((start: BulkStart) => void startRun(start, onSettled), [onSettled]),
    checkUnknown: useCallback(() => void checkRun(onSettled), [onSettled]),
    dismiss: () => { if (!state.running) { writers.clear(); publish({ batch: undefined }); } },
  };
}

/** For tests: forget any batch. */
export function resetBulkRun() { run++; writers.clear(); publish({ batch: undefined, running: false, checking: false }); }
