// Put up for sale / Take off sale (proposal §8 slice 7, journey J2): one
// dialog, from the Server page's action bar and the Servers list's row menu,
// that sets a server's sale record so nobody needs kubectl. It writes in two
// explicit steps: Check changes runs the patch as a server-side dry run and
// shows what will change, its impact and any refusal; only then, with a
// reason and the confirm box ticked, does the apply button write. Editing
// the form after the check asks for a new check.

import { Pill } from './fleet-ui';
import { FieldSelect } from './field-select';
import { INSTALL_SETTINGS_WORDS, SALE_WORDS as S } from '../../../shared/wording';
import { PLUGIN_ID, PROVIDER_PROJECT, fetchMachineCapacities, fetchMachineOfferings } from '../lib/api';
import { POOL_PATTERN, registrationLocations } from '../lib/capacity-registration';
import { displayLabel } from '../lib/display-names';
import { readFailure } from '../lib/failure';
import { lacksInstall } from '../lib/install-settings';
import { fetchCapacity } from '../lib/reservation';
import {
  choiceProblem, fetchCleaningPolicies, salePermission, newRequestId, offeringImpact, refusalOf, saleChanges, salePatch, saleVerb, takeOffImpact, writeSale,
  type Refusal, type SaleChoice, type SaleVerb,
} from '../lib/sale-settings';
import type { ServerStateView } from '../lib/server-status';
import type { MachineCapacity } from '../types';
import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { Button } from '@datum-cloud/datum-ui/button';
import { Checkbox } from '@datum-cloud/datum-ui/checkbox';
import { Dialog } from '@datum-cloud/datum-ui/dialog';
import { Input } from '@datum-cloud/datum-ui/input';
import { Label } from '@datum-cloud/datum-ui/label';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@datum-cloud/datum-ui/table';
import { Textarea } from '@datum-cloud/datum-ui/textarea';
import { Text } from '@datum-cloud/datum-ui/typography';
import { useQueries, useQuery, useQueryClient } from '@tanstack/react-query';
import { useEffect, useId, useMemo, useState } from 'react';

/** The server the dialog is for: its sale record as the page read it (with who holds it), and the name the page shows. */
export interface SaleTarget {
  capacity: MachineCapacity & { state?: ServerStateView };
  label: string;
}

const NEW_POOL = '+new';

/**
 * Why this staff user cannot change sale settings, or undefined when they
 * can, by a SelfSubjectAccessReview for patching sale records. While it is
 * being checked, and when it cannot be checked, the action stays disabled.
 */
export function useSalePermission(namespace = 'default', enabled = true): string | undefined {
  // Read once per namespace and kept: a page that shows no sale action asks nothing.
  const query = useQuery({ queryKey: [PLUGIN_ID, 'sale-permission', namespace], queryFn: () => salePermission(namespace), staleTime: Infinity, retry: false, enabled });
  if (query.isPending) return S.permissionChecking;
  if (query.isError) return S.permissionUnknown;
  return query.data.allowed ? undefined : query.data.reason ?? S.denied;
}

/**
 * Why this staff user cannot change sale settings in one of these
 * namespaces, or undefined when they can in all of them: the bulk bar's
 * check, one SelfSubjectAccessReview per namespace, each read once and kept.
 */
export function useSalePermissions(namespaces: string[], enabled = true): string | undefined {
  const answers = useQueries({ queries: namespaces.map((namespace) => ({ queryKey: [PLUGIN_ID, 'sale-permission', namespace], queryFn: () => salePermission(namespace), staleTime: Infinity, retry: false, enabled })) });
  for (const [index, query] of answers.entries()) {
    if (query.isPending) return S.permissionChecking;
    if (query.isError) return S.permissionUnknown;
    if (!query.data.allowed) return namespaces.length > 1 ? `${namespaces[index]}: ${query.data.reason ?? S.denied}` : query.data.reason ?? S.denied;
  }
  return undefined;
}

interface Preflight {
  /** The inputs the check ran with; a different key means the form changed since. */
  key: string;
  before: MachineCapacity;
  after: MachineCapacity;
  /** False when the API refused the reason annotation and the check passed without it. */
  withReason: boolean;
}

export function SaleDialog({ target, onClose, onDone, projectLabel }: {
  target: SaleTarget | undefined;
  onClose: () => void;
  /** Says what the write did. */
  onDone?: (text: string) => void;
  projectLabel?: (project: string) => string;
}) {
  const open = !!target;
  const queryClient = useQueryClient();
  const live = useQuery({ queryKey: [PLUGIN_ID, 'machinecapacity', target?.capacity.namespace, target?.capacity.name], queryFn: () => fetchCapacity(target!.capacity), enabled: open, staleTime: 0, gcTime: 0, retry: false });
  const current = live.data;
  const verb: SaleVerb | undefined = current ? saleVerb(current) : target ? saleVerb(target.capacity) : undefined;
  const putUp = verb === 'putUp';
  const namespace = target?.capacity.namespace ?? 'default';
  const capacities = useQuery({ queryKey: [PLUGIN_ID, 'machinecapacities', PROVIDER_PROJECT], queryFn: fetchMachineCapacities, enabled: open && putUp, retry: false });
  const locations = useQuery({ queryKey: [PLUGIN_ID, 'provider-locations'], queryFn: registrationLocations, enabled: open && putUp, staleTime: 0, retry: false });
  const policies = useQuery({ queryKey: [PLUGIN_ID, 'cleaningpolicies', namespace], queryFn: () => fetchCleaningPolicies(namespace), enabled: open && putUp, staleTime: 0, retry: false });
  const offerings = useQuery({ queryKey: [PLUGIN_ID, 'machineofferings', PROVIDER_PROJECT], queryFn: fetchMachineOfferings, enabled: open, retry: false });

  const [requestId, setRequestId] = useState(() => newRequestId());
  const [pool, setPool] = useState<string>();
  const [newPool, setNewPool] = useState('');
  const [location, setLocation] = useState<string>();
  const [cleaning, setCleaning] = useState<string>();
  const [reason, setReason] = useState('');
  const [confirmed, setConfirmed] = useState(false);
  const [preflight, setPreflight] = useState<Preflight>();
  const [refusal, setRefusal] = useState<Refusal>();
  const [busy, setBusy] = useState<'check' | 'write'>();
  const ids = { reason: useId(), confirm: useId(), newPool: useId() };

  // A new dialog is a new request.
  useEffect(() => { if (open) setRequestId(newRequestId()); }, [open, target?.capacity.name]);

  const pools = useMemo(() => [...new Set((capacities.data ?? []).filter((item) => item.namespace === namespace).map((item) => item.pool).filter((name): name is string => !!name))].sort(), [capacities.data, namespace]);
  const usable = locations.data ?? [];
  const policyNames = policies.data ?? [];
  // Each field starts from the record, else from the only choice there is.
  const poolChoice = pool ?? current?.pool ?? (pools.length === 1 ? pools[0] : '');
  const chosenPool = poolChoice === NEW_POOL ? newPool.trim() : poolChoice;
  // A Location or cleaning policy the record names but that no longer exists is not a default: admission would refuse it.
  const currentLocation = current?.location && usable.some((item) => item.metadata.name === current.location) ? current.location : undefined;
  const currentCleaning = current?.cleaningPolicy && policyNames.includes(current.cleaningPolicy) ? current.cleaningPolicy : undefined;
  const chosenLocation = location ?? currentLocation ?? (usable.length === 1 ? usable[0].metadata.name : '');
  const chosenCleaning = cleaning ?? currentCleaning ?? (policyNames.length === 1 ? policyNames[0] : '');
  const choice: SaleChoice = { pool: chosenPool, location: chosenLocation, cleaningPolicy: chosenCleaning, reason };
  const key = JSON.stringify([verb, current?.resourceVersion, choice]);
  const fresh = preflight?.key === key;
  const changes = preflight ? saleChanges(preflight.before, preflight.after) : [];

  const reading = live.isPending || (putUp && (locations.isPending || policies.isPending || capacities.isPending));
  const blocked = live.error ? readFailure(live.error).reason
    : current?.deleting ? S.deleting
      : current && !current.resourceVersion ? 'The sale record was read without a version, so a write cannot be guarded.'
        : putUp && locations.error ? `Locations could not be read: ${readFailure(locations.error).reason}.`
          : putUp && policies.error ? `Cleaning policies could not be read: ${readFailure(policies.error).reason}.`
            : putUp && locations.data && !usable.length ? S.noLocation
              : putUp && policies.data && !policyNames.length ? S.noCleaning : undefined;
  const problem = verb ? choiceProblem(verb, choice) : undefined;

  const reset = () => {
    setPool(undefined); setNewPool(''); setLocation(undefined); setCleaning(undefined); setReason('');
    setConfirmed(false); setPreflight(undefined); setRefusal(undefined); setBusy(undefined);
  };
  const close = () => { if (busy === 'write') return; reset(); onClose(); };

  const check = async () => {
    if (!current || !verb || problem) return;
    setBusy('check'); setRefusal(undefined); setConfirmed(false);
    const run = (withReason: boolean) => writeSale(current, salePatch(current, verb, choice, { requestId, withReason }), { dryRun: true });
    try {
      setPreflight({ key, before: current, after: await run(true), withReason: true });
    } catch (error) {
      const first = refusalOf(error, requestId);
      if (first.kind === 'reason') {
        // The API refuses the reason annotation (registration admission before fleet#441): check the change alone.
        try {
          setPreflight({ key, before: current, after: await run(false), withReason: false });
        } catch (second) {
          setPreflight(undefined); setRefusal(refusalOf(second, requestId));
        }
      } else {
        setPreflight(undefined); setRefusal(first);
        if (first.kind === 'conflict') void live.refetch();
      }
    } finally {
      setBusy(undefined);
    }
  };

  const apply = async () => {
    if (!current || !verb || !preflight || !fresh || !confirmed || !target) return;
    setBusy('write'); setRefusal(undefined);
    try {
      await writeSale(current, salePatch(current, verb, choice, { requestId, withReason: preflight.withReason }), { dryRun: false });
    } catch (error) {
      const failed = refusalOf(error, requestId);
      setRefusal(failed); setPreflight(undefined); setConfirmed(false); setBusy(undefined);
      if (failed.kind === 'conflict') void live.refetch();
      void invalidate();
      return;
    }
    void invalidate();
    const text = (preflight.withReason ? S.done : S.doneNoReason)(target.label, verb, requestId);
    reset();
    onDone?.(text);
    onClose();
  };
  const invalidate = () => Promise.all([
    queryClient.invalidateQueries({ queryKey: [PLUGIN_ID, 'machinecapacities', PROVIDER_PROJECT] }),
    queryClient.invalidateQueries({ queryKey: [PLUGIN_ID, 'machinecapacity'] }),
  ]);

  const verbWord = putUp ? S.putUp : S.takeOff;
  const label = target?.label ?? '';
  const impact = preflight && (putUp ? offeringImpact(preflight.before, preflight.after, offerings.isError ? undefined : offerings.data ?? []) : [...takeOffImpact(target!.capacity, projectLabel), ...offeringImpact(preflight.before, preflight.after, offerings.isError ? undefined : offerings.data ?? [])]);
  const poolOptions = [...pools.map((name) => ({ value: name, label: name })), { value: NEW_POOL, label: S.poolNew }];
  const newPoolUnknown = poolChoice === NEW_POOL && !!chosenPool && POOL_PATTERN.test(chosenPool) && !pools.includes(chosenPool);

  return (
    <Dialog open={open} onOpenChange={(next) => !next && close()}>
      <Dialog.Content className="fleet-dialog w-full focus:ring-0 focus:outline-none sm:max-w-xl">
        <Dialog.Header title={S.title(verbWord, label)} description={putUp ? S.putUpEffect : S.takeOffEffect} className="border-b" />
        <Dialog.Body className="space-y-0">
          <div className="space-y-4 px-5" data-testid="fleet-plugin-sale-dialog" data-verb={verb}>
            {blocked && <Alert variant="destructive" data-testid="fleet-plugin-sale-blocked"><AlertDescription>{blocked}</AlertDescription></Alert>}
            {!blocked && putUp && (
              <div className="grid gap-3 lg:grid-cols-3">
                <Label className="flex flex-col items-stretch gap-1">
                  {S.pool}
                  <FieldSelect required value={poolChoice} onValueChange={setPool} placeholder={S.choose(S.pool)} options={poolOptions} disabled={reading} />
                </Label>
                <Label className="flex flex-col items-stretch gap-1">
                  {S.location}
                  <FieldSelect required value={chosenLocation} onValueChange={setLocation} placeholder={S.choose(S.location)} disabled={reading}
                    options={usable.map((item) => ({ value: item.metadata.name, label: displayLabel(item), hint: displayLabel(item) === item.metadata.name ? undefined : item.metadata.name }))} />
                </Label>
                <Label className="flex flex-col items-stretch gap-1">
                  {S.cleaning}
                  <FieldSelect required value={chosenCleaning} onValueChange={setCleaning} placeholder={S.choose(S.cleaning)} disabled={reading} options={policyNames.map((name) => ({ value: name, label: name }))} />
                </Label>
              </div>
            )}
            {!blocked && putUp && poolChoice === NEW_POOL && (
              <div className="space-y-1">
                <Label htmlFor={ids.newPool}>{S.poolNewName}</Label>
                <Input id={ids.newPool} value={newPool} onChange={(event) => setNewPool(event.target.value)} autoComplete="off" data-testid="fleet-plugin-sale-new-pool" />
                {newPoolUnknown && <Text as="p" size="xs" className="text-amber-700" data-testid="fleet-plugin-sale-new-pool-warning">{S.poolNewWarning(chosenPool)}</Text>}
              </div>
            )}
            {!blocked && putUp && current && lacksInstall(current) && (
              <Alert variant="warning" data-testid="fleet-plugin-sale-no-install"><AlertDescription>{INSTALL_SETTINGS_WORDS.warning}{!current.reservedForRef && ` ${INSTALL_SETTINGS_WORDS.warningUnreserved}`}</AlertDescription></Alert>
            )}
            {!blocked && (
              <div className="space-y-1">
                <Label htmlFor={ids.reason}>{S.reason}</Label>
                <Textarea id={ids.reason} value={reason} onChange={(event) => setReason(event.target.value)} placeholder={S.reasonPlaceholder} rows={2} required aria-describedby={`${ids.reason}-hint`} data-testid="fleet-plugin-sale-reason" />
                <Text as="p" id={`${ids.reason}-hint`} size="xs" textColor="muted">{S.reasonHint}</Text>
              </div>
            )}
            {refusal && (
              <Alert variant={refusal.kind === 'conflict' ? 'warning' : 'destructive'} data-testid="fleet-plugin-sale-refusal" data-kind={refusal.kind}>
                <AlertDescription>{refusal.text}</AlertDescription>
              </Alert>
            )}
            {preflight && (
              <section aria-label={S.preflight} className="space-y-3 rounded-md border p-3" data-testid="fleet-plugin-sale-preflight" data-fresh={fresh}>
                <div className="flex flex-wrap items-center gap-2">
                  <Text size="xs" weight="semibold" textColor="muted" className="uppercase tracking-wide">{S.preflight}</Text>
                  {changes.length ? <Pill tone="ok">{S.willChange}</Pill> : <Pill tone="unknown">{S.alreadyDone}</Pill>}
                </div>
                {!fresh && <Text as="p" size="sm" className="text-amber-700" data-testid="fleet-plugin-sale-stale">{S.reviewStale}</Text>}
                {changes.length ? (
                  <Table aria-label={S.willChange} className="inventory-dense-table" data-testid="fleet-plugin-sale-changes">
                    <TableHeader><TableRow><TableHead>{S.field}</TableHead><TableHead>{S.before}</TableHead><TableHead>{S.after}</TableHead></TableRow></TableHeader>
                    <TableBody>
                      {changes.map((row) => <TableRow key={row.key} data-key={row.key}><TableCell className="text-muted-foreground">{row.label}</TableCell><TableCell>{row.before}</TableCell><TableCell className="font-semibold">{row.after}</TableCell></TableRow>)}
                    </TableBody>
                  </Table>
                ) : <Text as="p" size="sm" data-testid="fleet-plugin-sale-already">{S.alreadyDoneText(verb ?? 'putUp')}</Text>}
                <div className="space-y-1 rounded-md bg-muted/40 p-2" data-testid="fleet-plugin-sale-impact">
                  <Text as="p" size="xs" weight="semibold">{S.dryRun}</Text>
                  <Text as="p" size="sm">{S.dryRunPassed}</Text>
                  {impact?.map((line) => <Text as="p" size="sm" key={line}>{line}</Text>)}
                </div>
                {!preflight.withReason && <Alert variant="warning" data-testid="fleet-plugin-sale-no-reason"><AlertDescription>{S.reasonNotRecorded}</AlertDescription></Alert>}
                <Text as="p" size="xs" textColor="muted" data-testid="fleet-plugin-sale-request">{S.request(requestId)}</Text>
                {changes.length > 0 && fresh && (
                  <label htmlFor={ids.confirm} className="flex items-start gap-2 text-sm">
                    <Checkbox id={ids.confirm} checked={confirmed} onCheckedChange={(next) => setConfirmed(next === true)} data-testid="fleet-plugin-sale-confirm" />
                    <span>{S.confirm(label)}</span>
                  </label>
                )}
              </section>
            )}
          </div>
        </Dialog.Body>
        <Dialog.Footer className="border-t">
          <Button type="quaternary" theme="outline" htmlType="button" onClick={close} disabled={busy === 'write'}>{S.cancel}</Button>
          {(!preflight || !fresh) ? (
            <Button type="primary" htmlType="button" onClick={() => void check()} disabled={reading || !!blocked || !!problem || !!busy} loading={busy === 'check'} data-testid="fleet-plugin-sale-check" title={problem}>
              {reading ? S.reading : busy === 'check' ? S.reviewing : preflight ? S.reviewAgain : S.review}
            </Button>
          ) : changes.length > 0 && (
            <Button type="primary" htmlType="button" onClick={() => void apply()} disabled={!confirmed || !!busy || !!problem} loading={busy === 'write'} data-testid="fleet-plugin-sale-apply">
              {busy === 'write' ? S.applying : preflight.withReason ? verbWord : S.applyWithoutReason}
            </Button>
          )}
        </Dialog.Footer>
      </Dialog.Content>
    </Dialog>
  );
}
