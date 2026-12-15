import type { OfferingCapacities } from './offering-table';
import { writeFailure } from '../lib/failure';
import { useCreateMachineOffering, useMachineProfiles, usePatchMachineOffering } from '../lib/api';
import { currentCapacity, freeLabel, offeringPatch, poolCounts, toRawMachineOffering, type PoolCounts } from '../lib/offerings';
import type { MachineOffering, MachineProfile } from '../types';
import { ControlledFormSelect } from './form-select';
import { StatePopover } from './state-popover';
import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { Button } from '@datum-cloud/datum-ui/button';
import { Checkbox } from '@datum-cloud/datum-ui/checkbox';
import { Form } from '@datum-cloud/datum-ui/form';
import { ConformAdapter } from '@datum-cloud/datum-ui/form/adapters/conform';
import { Icon } from '@datum-cloud/datum-ui/icons';
import { Label } from '@datum-cloud/datum-ui/label';
import { Text } from '@datum-cloud/datum-ui/typography';
import { Info, PlusIcon } from 'lucide-react';
import { useEffect, useRef, useState } from 'react';
import { z } from 'zod';

const NAME_PATTERN = /^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/;
const NAME_MESSAGE =
  'Lowercase letters, numbers, and hyphens only. Must start and end with a letter or number.';

// An offering is what consumers are granted: the profiles it supports and
// the pool of MachineCapacities that serves them. Custom profiles and console
// access stay off; the first implementation supports power control but no
// console sessions.
export const editOfferingSchema = z.object({
  displayName: z.string().max(63, 'At most 63 characters.').optional(),
  allowedProfiles: z.array(z.string(), { error: 'Choose at least one hardware profile.' }).min(1, 'Choose at least one hardware profile.'),
  // "<namespace>/<pool>", chosen from the pools that MachineCapacities carry.
  capacity: z
    .string({ error: 'Choose a pool.' })
    .regex(/^[^/]+\/[^/]+$/, 'Choose a pool.'),
  powerControl: z.boolean().optional(),
  reservedOnly: z.boolean().optional(),
});

export const createOfferingSchema = editOfferingSchema.extend({
  name: z.string({ error: 'Name is required.' }).max(63, 'At most 63 characters.').regex(NAME_PATTERN, NAME_MESSAGE),
});

function ProfileChoices({ profiles, offering }: { profiles: MachineProfile[] | undefined; offering?: MachineOffering }) {
  // A profile the offering names but that no longer exists stays listed, so
  // saving does not silently drop it.
  const known = new Map((profiles ?? []).map((p) => [p.name, p]));
  const names = [...new Set([...(profiles ?? []).map((p) => p.name), ...(offering?.allowedProfiles ?? [])])].sort();
  if (!names.length) {
    return (
      <Text as="p" textColor="muted">
        No hardware profiles yet.
      </Text>
    );
  }
  // Checkboxes sharing a name submit as an array, which the schema parses.
  return (
    <div className="flex flex-col gap-2">
      {names.map((name) => {
        const profile = known.get(name);
        return (
          <Label key={name} className="flex items-center gap-2">
            <Checkbox name="allowedProfiles" value={name} defaultChecked={offering?.allowedProfiles.includes(name)} />
            <Text weight="medium">{name}</Text>
            <Text textColor="muted">{profile ? `${profile.cpu} · ${profile.memory}` : 'Missing'}</Text>
          </Label>
        );
      })}
    </div>
  );
}

export interface CapacityPool { namespace: string; pool: string; counts?: PoolCounts }

// The pools that existing MachineCapacities carry, with how many servers each
// holds and how many are free. An offering picks one of these, so a typo
// cannot select nothing. An edited offering's own pool stays a choice even
// when no capacity carries it, or capacity cannot be read (its counts are
// then unknown).
export function capacityPools(capacities: OfferingCapacities, current?: { namespace?: string; pool?: string }): CapacityPool[] {
  const keys = new Map<string, { namespace: string; pool: string }>();
  if (current?.namespace && current.pool) keys.set(`${current.namespace}/${current.pool}`, { namespace: current.namespace, pool: current.pool });
  const list = Array.isArray(capacities) ? capacities : [];
  for (const c of list) if (c.pool && c.namespace) keys.set(`${c.namespace}/${c.pool}`, { namespace: c.namespace, pool: c.pool });
  return [...keys.values()]
    .map((p) => ({ ...p, ...(Array.isArray(capacities) && { counts: poolCounts(list, p.namespace, p.pool) }) }))
    .sort((a, b) => a.pool.localeCompare(b.pool) || a.namespace.localeCompare(b.namespace));
}

function PoolChoices({ capacities, offering }: { capacities: OfferingCapacities; offering?: MachineOffering }) {
  const pools = capacityPools(capacities, offering && { namespace: offering.capacityNamespace, pool: offering.capacityPool });
  if (!pools.length) {
    return (
      <Text as="p" textColor="muted">
        {capacities === 'unknown' ? 'Capacity could not be read.' : 'No pools yet.'}
      </Text>
    );
  }
  // The namespace shows only when two namespaces share a pool name.
  const shared = (pool: string) => pools.filter((p) => p.pool === pool).length > 1;
  return (
    <ControlledFormSelect placeholder="Choose a pool">
      {pools.map((p) => (
        <Form.SelectItem key={`${p.namespace}/${p.pool}`} value={`${p.namespace}/${p.pool}`}>
          {p.pool}{shared(p.pool) ? ` (${p.namespace})` : ''} · {p.counts ? freeLabel(p.counts) : '?'}
        </Form.SelectItem>
      ))}
    </ControlledFormSelect>
  );
}

/**
 * Form.Dialog validates only on submit, so an error stays on screen after
 * its field is fixed until the next submit. Once a submit has failed, this
 * validates again on every edit, so each error clears as its field is fixed.
 */
export function RevalidateAfterSubmit() {
  const { form } = Form.useFormContext();
  const submitted = form.formState.submitCount > 0;
  // The conform form changes identity on every render; the listener reads the latest.
  const conform = useRef<{ validate?: (payload?: { name?: string }) => void } | undefined>(undefined);
  conform.current = (form as { raw?: { form?: { validate?: (payload?: { name?: string }) => void } } }).raw?.form;
  useEffect(() => {
    const element = typeof document === 'undefined' ? null : document.getElementById(form.id);
    if (!submitted || !element) return;
    // Typed fields raise input, selects raise change, and datum-ui checkboxes
    // click their hidden input once checked; the field is validated by name
    // after the event, when the form data holds the new value.
    const validate = (event: Event) => {
      const target = event.target;
      const name = target instanceof HTMLInputElement || target instanceof HTMLSelectElement || target instanceof HTMLTextAreaElement ? target.name : '';
      if (name) setTimeout(() => element.isConnected && conform.current?.validate?.({ name }));
    };
    const events = ['input', 'change', 'click'];
    for (const type of events) element.addEventListener(type, validate);
    return () => {
      for (const type of events) element.removeEventListener(type, validate);
    };
  }, [form.id, submitted]);
  return null;
}

function OfferingFields({ offering, capacities, error }: { offering?: MachineOffering; capacities: OfferingCapacities; error: Error | null }) {
  const { data: profiles } = useMachineProfiles();
  return (
    <div className="space-y-4 px-5" data-testid="fleet-plugin-offering-form">
      <RevalidateAfterSubmit />
      {error && (
        <Alert variant="destructive">
          <AlertDescription>{writeFailure(error).reason}</AlertDescription>
        </Alert>
      )}
      {!offering && (
        <Form.Field name="name" label="Name" required>
          <Form.Input autoFocus placeholder="e.g. standard-metal" />
        </Form.Field>
      )}
      <Form.Field name="displayName" label="Display name">
        <Form.Input placeholder="e.g. Standard metal" />
      </Form.Field>
      <Form.Field name="allowedProfiles" label="Hardware profiles" required>
        <ProfileChoices profiles={profiles} offering={offering} />
      </Form.Field>
      <Form.Field name="capacity" label="Pool" required>
        <PoolChoices capacities={capacities} offering={offering} />
      </Form.Field>
      <Form.Field name="powerControl">
        <Form.Checkbox label="Let consumers turn machines on and off" />
      </Form.Field>
      <div className="fleet-checkbox-row">
        <Form.Field name="reservedOnly">
          <Form.Checkbox label="Reserved servers only" />
        </Form.Field>
        <StatePopover
          label={<Info size={13} aria-hidden="true" />}
          labelText="About reserved servers only"
          reason="A project gets it, with no access grant, while a server in the pool is reserved for it, and can use only those servers."
          testId="fleet-plugin-offering-reserved-only-help"
        />
      </div>
    </div>
  );
}

const DIALOG_CLASS = 'w-full focus:ring-0 focus:outline-none sm:max-w-lg';

/**
 * Form.Dialog closes once its submit handler settles, and leaves it open only
 * when the handler throws. Each dialog awaits its write, so a failed write
 * keeps the dialog open with its error; this marks the rejection handled.
 */
export const keepOpen = () => {};

// Errors render in the dialog because staff-portal does not share its toast
// module with plugins.
export function CreateOfferingDialog({ capacities, onDone }: { capacities: OfferingCapacities; onDone?: (result: string) => void }) {
  const [open, setOpen] = useState(false);
  const mutation = useCreateMachineOffering();

  const setOpenAndReset = (next: boolean) => {
    if (next) mutation.reset();
    setOpen(next);
  };

  return (
    <>
      <Button
        type="primary"
        theme="solid"
        size="small"
        htmlType="button"
        className="w-full sm:w-auto"
        onClick={() => setOpenAndReset(true)}>
        <Icon icon={PlusIcon} className="size-4" />
        Create offering
      </Button>
      <ConformAdapter>
        <Form.Dialog
          // Cancel and Escape close it; the header X has no accessible name and would take first focus.
          showHeaderClose={false}
          open={open}
          onOpenChange={setOpenAndReset}
          title="Create an offering"
          schema={createOfferingSchema}
          defaultValues={{ powerControl: true }}
          onSubmit={async (values) => {
            await mutation.mutateAsync(toRawMachineOffering(values));
            onDone?.(values.reservedOnly ? `Created ${values.displayName || values.name}. Reserve a server in its pool for a project to sell it.` : `Created ${values.displayName || values.name}. Grant it to a project to sell it.`);
          }}
          onError={keepOpen}
          loading={mutation.isPending}
          submitText="Create"
          submitTextLoading="Creating..."
          className={DIALOG_CLASS}>
          <OfferingFields capacities={capacities} error={mutation.error} />
        </Form.Dialog>
      </ConformAdapter>
    </>
  );
}

/** Edits an offering in place. Its name is fixed; the write is refused if the offering changed since it was read. */
export function EditOfferingDialog({
  offering,
  capacities,
  onClose,
  onDone,
}: {
  offering: MachineOffering | undefined;
  capacities: OfferingCapacities;
  onClose: () => void;
  onDone?: (result: string) => void;
}) {
  const mutation = usePatchMachineOffering();
  const close = () => {
    mutation.reset();
    onClose();
  };
  return (
    <ConformAdapter>
      <Form.Dialog
        // Cancel and Escape close it; the header X has no accessible name and would take first focus.
        showHeaderClose={false}
        // Remount per offering and version so defaults never carry over.
        key={`${offering?.name}/${offering?.resourceVersion}`}
        open={!!offering}
        onOpenChange={(open) => !open && close()}
        title={`Edit ${offering?.label ?? ''}`}
        schema={editOfferingSchema}
        defaultValues={offering && { displayName: offering.displayName, capacity: currentCapacity(offering), powerControl: offering.powerControl, reservedOnly: !!offering.reservedOnly }}
        onSubmit={async (values) => {
          if (!offering) return;
          await mutation.mutateAsync({ name: offering.name, patch: offeringPatch(offering, values) });
          onDone?.(`Saved ${values.displayName || offering.label}.`);
        }}
        onError={keepOpen}
        loading={mutation.isPending}
        submitText="Save"
        submitTextLoading="Saving..."
        className={DIALOG_CLASS}>
        {offering && <OfferingFields offering={offering} capacities={capacities} error={mutation.error} />}
      </Form.Dialog>
    </ConformAdapter>
  );
}
