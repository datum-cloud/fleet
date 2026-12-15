import { Spinner } from '@datum-cloud/datum-ui/spinner';
import { readFailure, writeFailure } from '../lib/failure';
import { Button } from '@datum-cloud/datum-ui/button';
import { Input } from '@datum-cloud/datum-ui/input';
import { Label } from '@datum-cloud/datum-ui/label';
import { RadioGroup, RadioGroupItem } from '@datum-cloud/datum-ui/radio-group';
import { useQuery } from '@tanstack/react-query';
import { Link, useParams } from 'react-router';
import { useContext, useEffect, useId, useLayoutEffect, useMemo, useRef, useState, type FormEvent, type ReactNode } from 'react';
import type { Device, PhysicalRecord } from '../../../shared/fleet-api';
import {
  capacityNameFor, offeredServer, POOL_MESSAGE, POOL_PATTERN, registerCapacity, registrationCapacities, registrationChoices, registrationDevices, registrationLocations, registrationPermission,
  registrationModels, registrationPools, registrationSiteRecords, RegistrationUnknown, searchChoices, type RegistrationChoice,
} from '../lib/capacity-registration';
import { InventoryOperationContext, InventoryOperationReadyContext, InventoryOperationScope, type InventoryOperation } from '../lib/inventory-operation';
import { useInventoryRead } from '../lib/inventory-read';
import { collidingLabels, displayLabel, distinctLabel } from '../lib/display-names';
import type { ProjectLocation } from '../lib/machines';
import { FieldSelect } from './field-select';
import { confirmInventoryDismissal, InventoryDraftGuard, InventoryForm, InventoryFormSurface } from './inventory-form-surface';
import { InventorySessionBoundary } from './inventory-session-boundary';
import { StatePopover } from './state-popover';
import { Info } from 'lucide-react';
import './capacity.css';

/** A Device to preselect when the dialog opens, such as the one a Device page shows. */
export interface InitialDevice { namespace: string; name: string }

export function CreateCapacityDialog({ onRegistered, initialDevice }: { onRegistered?: () => void; initialDevice?: InitialDevice }) {
  return <InventorySessionBoundary pending={<UnavailableTrigger reason="Checking registration session…" />} unavailable={() => <UnavailableTrigger reason="Registration unavailable: a verified staff session is required." />}><CapacityRegistrationForm onRegistered={onRegistered} initialDevice={initialDevice} /></InventorySessionBoundary>;
}

// Without a verified session the trigger is disabled and opens nothing; the
// reason is its tooltip and accessible description.
function UnavailableTrigger({ reason }: { reason: string }) {
  const id = useId();
  return <div className="inventory-management-controls"><Button type="primary" size="small" disabled aria-describedby={id}>Register server</Button><span id={id} className="inventory-visually-hidden">{reason}</span><StatePopover label={<Info size={14} aria-hidden="true" />} labelText="Why unavailable" reason={reason} testId="fleet-plugin-unavailable-reason" /></div>;
}

/** Why there is nothing to pick: a read failed, inventory has no server, or every server is registered. */
export type RegistrationEmpty = { kind: 'unread'; text: string } | { kind: 'no-servers' | 'all-registered' };

/** Undefined while there is something to pick, or the reads have not answered. */
export function registrationEmpty({ devicesError, capacitiesError, devices, choices, types }: { devicesError?: unknown; capacitiesError?: unknown; devices?: Device[]; choices?: RegistrationChoice[]; types?: PhysicalRecord[] }): RegistrationEmpty | undefined {
  if (devicesError) return { kind: 'unread', text: `Inventory could not be read: ${readFailure(devicesError).reason}.` };
  if (capacitiesError) return { kind: 'unread', text: `Registered servers could not be read: ${readFailure(capacitiesError).reason}.` };
  if (!devices || !choices || choices.length) return undefined;
  return { kind: devices.some(device => offeredServer(device, types)) ? 'all-registered' : 'no-servers' };
}

// One line in place of the list, saying what to do next: read again, or add servers in Inventory, where they come from.
function EmptyLine({ empty, onReadAgain }: { empty: RegistrationEmpty; onReadAgain: () => void }) {
  const { slug } = useParams();
  const inventory = slug ? <Link className="fleet-link" to={`/plugins/${slug}/inventory/create/device`}>Inventory</Link> : 'Inventory';
  return <p className="fleet-register-empty" role={empty.kind === 'unread' ? 'alert' : 'status'} data-testid="fleet-plugin-register-empty">
    {empty.kind === 'unread'
      ? <>{empty.text} <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link fleet-read-again" onClick={onReadAgain}>Read again</Button></>
      : empty.kind === 'no-servers' ? <>No servers yet. Add one with its BMC address in {inventory}.</>
        : <>Every server is registered. Add new ones in {inventory}.</>}
  </p>;
}

/** Why no server can be registered now: the provider's Locations are unread, or none is usable. Undefined while they are read or one is usable. */
export function locationsEmpty(error: unknown, locations: ProjectLocation[] | undefined): RegistrationEmpty | undefined {
  if (error) return { kind: 'unread', text: `Locations could not be read: ${readFailure(error).reason}.` };
  if (locations && !locations.length) return { kind: 'unread', text: 'No location is ready to place servers in.' };
  return undefined;
}

/**
 * The Location a new server is registered in: the only usable one without
 * asking, else the one chosen.
 */
export function registrationLocation(locations: ProjectLocation[] | undefined, chosen: string): string {
  if (locations?.length === 1) return locations[0].metadata.name;
  return locations?.some(location => location.metadata.name === chosen) ? chosen : '';
}

/** The pool picker's value for a pool typed in. Pool names never contain a space. */
export const NEW_POOL = 'new pool';

/** The pool a pool choice names: the one typed for a new pool, else the one picked. */
export const chosenPool = (choice: string, typed: string) => (choice === NEW_POOL ? typed.trim() : choice);

/**
 * Where a server is registered: its pool (an existing one, or a new one
 * typed in) and, when there is more than one usable, its Location. Register
 * server and Mark as capacity share it.
 */
export function PlaceFields({ pools, poolChoice, onPoolChoice, newPool, onNewPool, locations, locationChoice, onLocationChoice, children }: {
  pools: string[]; poolChoice: string; onPoolChoice: (value: string) => void; newPool: string; onNewPool: (value: string) => void;
  locations?: ProjectLocation[]; locationChoice: string; onLocationChoice: (value: string) => void; children?: ReactNode;
}) {
  const poolValid = POOL_PATTERN.test(chosenPool(poolChoice, newPool));
  return <div className="fleet-register-pool">
    {children}
    <Label>Pool<FieldSelect required value={poolChoice} onValueChange={onPoolChoice} placeholder="Choose a pool" options={[...pools.map(value => ({ value, label: value })), { value: NEW_POOL, label: 'New pool…' }]} /></Label>
    {poolChoice === NEW_POOL && <Label>New pool name<Input required value={newPool} maxLength={63} aria-invalid={!!newPool && !poolValid} onChange={event => onNewPool(event.target.value)} placeholder="e.g. general-metal" /></Label>}
    {poolChoice === NEW_POOL && !!newPool && !poolValid && <p className="fleet-device-picker-missing" role="status">{POOL_MESSAGE}</p>}
    {(locations?.length ?? 0) > 1 && <Label>Location<FieldSelect required value={locationChoice} onValueChange={onLocationChoice} placeholder="Choose a Location" options={locations!.map(item => ({ value: item.metadata.name, label: displayLabel(item), hint: displayLabel(item) === item.metadata.name ? undefined : item.metadata.name }))} /></Label>}
  </div>;
}

// The servers that can be registered, searchable by name, site and model.
// Registrable servers come first; the rest are listed, disabled, with what
// is missing phrased as the action that would fix it.
function DevicePicker({ choices, selected, search, onSearch, onSelect }: {
  choices: RegistrationChoice[]; selected?: string; search: string;
  onSearch: (value: string) => void; onSelect: (choice: RegistrationChoice) => void;
}) {
  const idPrefix = useId();
  const colliding = useMemo(() => collidingLabels(choices.map(choice => choice.label)), [choices]);
  const shown = searchChoices(choices, search);
  return <fieldset className="fleet-device-picker">
    <legend>Server</legend>
    <Input type="search" aria-label="Search servers by name, site or model" placeholder="Search by name, site or model" value={search} onChange={event => onSearch(event.target.value)} />
    <RadioGroup aria-label="Server" value={selected ?? ''} onValueChange={value => { const choice = shown.find(item => item.device.metadata.uid === value); if (choice) onSelect(choice); }} className="fleet-device-picker-list" data-testid="fleet-plugin-register-devices" asChild>
      <ul>
      {shown.map(choice => {
        const uid = choice.device.metadata.uid ?? `unidentified/${choice.device.metadata.name}`;
        const name = distinctLabel(choice.label, choice.device.metadata.name, colliding);
        const id = `${idPrefix}-${uid}`;
        return <li key={uid}>
          <label htmlFor={id} data-disabled={choice.action ? '' : undefined} title={choice.label === choice.device.metadata.name ? undefined : choice.device.metadata.name}>
            <RadioGroupItem id={id} value={uid} disabled={!!choice.action || !choice.device.metadata.uid} aria-label={choice.action ? `${name}: ${choice.action}` : name} />
            <span className="fleet-device-picker-name">{name}</span>
            {(choice.site || choice.model) && <span className="fleet-device-picker-meta">{[choice.site, choice.model].filter(Boolean).join(' · ')}</span>}
            {choice.action && <span className="fleet-device-picker-missing">{choice.action}</span>}
          </label>
        </li>;
      })}
      {!shown.length && <li><p className="fleet-device-picker-empty">No server matches.</p></li>}
      </ul>
    </RadioGroup>
  </fieldset>;
}

export function CapacityRegistrationForm({ onRegistered, initialDevice }: { onRegistered?: () => void; initialDevice?: InitialDevice }) {
  const parent = useContext(InventoryOperationContext);
  const ready = useContext(InventoryOperationReadyContext);
  const [scope] = useState(() => new InventoryOperationScope());
  const operation = useRef<InventoryOperation | undefined>(undefined);
  const operationID = useRef('');
  const preselected = useRef(false);
  const [open, setOpen] = useState(false);
  const [selected, setSelected] = useState<Device>();
  const [search, setSearch] = useState('');
  const [poolChoice, setPoolChoice] = useState('');
  const [newPool, setNewPool] = useState('');
  const [locationChoice, setLocationChoice] = useState('');
  const [pending, setPending] = useState(false);
  const [unknown, setUnknown] = useState(false);
  const [message, setMessage] = useState('');
  const hintID = useId();
  const readPermission = useInventoryRead(registrationPermission);
  const permission = useQuery({ queryKey: ['capacity-registration-permission'], queryFn: readPermission, retry: false, refetchOnWindowFocus: false });
  const reading = open && permission.data === true;
  const readDevices = useInventoryRead(registrationDevices);
  const devices = useQuery({ queryKey: ['capacity-registration-devices'], queryFn: readDevices, enabled: reading, retry: false, refetchOnWindowFocus: false });
  const readCapacities = useInventoryRead(registrationCapacities);
  const capacities = useQuery({ queryKey: ['capacity-registration-capacities'], queryFn: readCapacities, enabled: reading, retry: false, refetchOnWindowFocus: false });
  // Sites only label and search the list; without them it still works.
  const readSites = useInventoryRead(registrationSiteRecords);
  const sites = useQuery({ queryKey: ['capacity-registration-sites'], queryFn: readSites, enabled: reading, retry: false, refetchOnWindowFocus: false });
  // Every server is registered in a Location: the only usable one silently, or one chosen when there are several.
  const readLocations = useInventoryRead(registrationLocations);
  const locations = useQuery({ queryKey: ['capacity-registration-locations'], queryFn: readLocations, enabled: reading, retry: false, refetchOnWindowFocus: false });
  const location = registrationLocation(locations.data, locationChoice);
  // Models exclude a Device whose class is not server; unreadable, they exclude nothing.
  const readModels = useInventoryRead(registrationModels);
  const models = useQuery({ queryKey: ['capacity-registration-models'], queryFn: readModels, enabled: reading, retry: false, refetchOnWindowFocus: false });
  const modelsSettled = !!models.data || models.isError;
  const choices = useMemo(() => devices.data && capacities.data && modelsSettled ? registrationChoices(devices.data, capacities.data, sites.data, models.data) : undefined, [devices.data, capacities.data, sites.data, models.data, modelsSettled]);
  const pools = useMemo(() => registrationPools(capacities.data ?? []), [capacities.data]);
  useLayoutEffect(() => { scope.startLifecycle(); return () => scope.invalidate(); }, [scope]);
  // The pool starts as the only existing one, or a new one when there is none.
  useEffect(() => {
    if (!open || !capacities.data || poolChoice) return;
    setPoolChoice(pools.length === 1 ? pools[0] : pools.length ? '' : NEW_POOL);
  }, [open, capacities.data, pools, poolChoice]);
  // A Device page opens the dialog with its Device chosen; when that Device
  // cannot be registered yet, the search shows it with what is missing.
  useEffect(() => {
    if (!open || !choices || !initialDevice || preselected.current) return;
    preselected.current = true;
    const choice = choices.find(item => item.device.metadata.name === initialDevice.name && item.device.metadata.namespace === initialDevice.namespace);
    if (choice && !choice.action) setSelected(structuredClone(choice.device));
    else if (choice) setSearch(choice.device.metadata.name);
  }, [open, choices, initialDevice]);
  const available = ready && !!parent && permission.data === true;
  const pool = chosenPool(poolChoice, newPool);
  const poolValid = POOL_PATTERN.test(pool);
  const dirty = !!selected || !!newPool;
  const dismiss = () => {
    if (confirmInventoryDismissal(dirty, pending, unknown)) { scope.invalidate(); setOpen(false); }
  };
  async function submit(event: FormEvent) {
    event.preventDefault();
    if (!available || pending || unknown || !selected || !poolValid || !location || !operation.current) return;
    setPending(true); setMessage('');
    try {
      // The new row in the table is the confirmation; no message outlives the dialog.
      await registerCapacity(selected, operationID.current, operation.current, { pool, location });
      setSelected(undefined); setOpen(false); onRegistered?.();
    } catch (error) {
      setUnknown(error instanceof RegistrationUnknown);
      setMessage(writeFailure(error).reason);
    } finally { setPending(false); }
  }
  const status = message ? <p role="alert">{message}</p> : null;
  const hint = available ? undefined : { id: hintID, text: permission.isPending ? 'Checking registration permission…' : permission.error ? 'Registration unavailable: authorization could not be checked.' : 'Registration denied or unavailable for this session.' };
  const loading = devices.isPending || capacities.isPending || locations.isPending || models.isPending;
  const empty = registrationEmpty({ devicesError: devices.error, capacitiesError: capacities.error, devices: devices.data, choices, types: models.data }) ?? locationsEmpty(locations.error, locations.data);
  const blocked = empty?.kind === 'unread';
  const readAgain = () => { if (devices.error) void devices.refetch(); if (capacities.error) void capacities.refetch(); if (locations.error || locations.data?.length === 0) void locations.refetch(); };
  const locationLabel = (name: string) => { const found = locations.data?.find(item => item.metadata.name === name); return found ? displayLabel(found) : name; };
  const selectedUID = selected?.metadata.uid;
  const selectedLabel = selected && choices?.find(choice => choice.device.metadata.uid === selectedUID)?.label;
  return <>
    <InventoryDraftGuard dirty={open && dirty} pending={pending} uncertain={unknown} />
    <InventoryFormSurface open={open} title="Register server" status={status} hint={hint} hintPopover onDismiss={dismiss} trigger={<Button type="primary" size="small" disabled={!available} aria-describedby={hint?.id} onClick={() => {
      scope.startLifecycle(); operation.current = scope.begin(parent); operationID.current = crypto.randomUUID();
      preselected.current = false;
      setSelected(undefined); setSearch(''); setPoolChoice(''); setNewPool(''); setLocationChoice(''); setUnknown(false); setMessage(''); setOpen(true);
    }}>Register server</Button>}>
      <InventoryForm onSubmit={event => void submit(event)} message={message}>
        <fieldset disabled={pending || unknown || !available}>
          {loading && !blocked && <p role="status" className="inventory-loading"><Spinner aria-hidden="true" />Loading servers…</p>}
          {empty && <EmptyLine empty={empty} onReadAgain={readAgain} />}
          {choices && !empty && <DevicePicker choices={choices} selected={selectedUID} search={search} onSearch={setSearch} onSelect={choice => setSelected(structuredClone(choice.device))} />}
          {choices && !empty && <PlaceFields pools={pools} poolChoice={poolChoice} onPoolChoice={setPoolChoice} newPool={newPool} onNewPool={setNewPool} locations={locations.data} locationChoice={locationChoice} onLocationChoice={setLocationChoice} />}
          {selected && poolValid && <p className="fleet-register-effect" data-testid="fleet-plugin-register-effect" title={`Creates MachineCapacity ${capacityNameFor(selected)}, Disabled, for Device ${selected.metadata.name}${location ? `, in Location ${locationLabel(location)}` : ''}.`}>
            Adds {selectedLabel ?? selected.metadata.name} to {pool}, not for sale until it is put up for sale. Nothing on the server changes.
          </p>}
          <Button htmlType="submit" disabled={!selected || !poolValid || !location || !!blocked || pending || unknown}>Register</Button>
        </fieldset>
        <Button htmlType="button" onClick={dismiss} disabled={pending}>Close</Button>
      </InventoryForm>
    </InventoryFormSurface>
  </>;
}
