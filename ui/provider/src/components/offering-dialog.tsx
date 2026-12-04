import type { OfferingCapacities } from './offering-table';
import { useCreateMachineOffering, useMachineProfiles, usePatchMachineOffering } from '../lib/api';
import { currentCapacity, offeringPatch, toRawMachineOffering } from '../lib/offerings';
import type { MachineOffering, MachineProfile } from '../types';
import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { Button } from '@datum-cloud/datum-ui/button';
import { Checkbox } from '@datum-cloud/datum-ui/checkbox';
import { Form } from '@datum-cloud/datum-ui/form';
import { ConformAdapter } from '@datum-cloud/datum-ui/form/adapters/conform';
import { Icon } from '@datum-cloud/datum-ui/icons';
import { Label } from '@datum-cloud/datum-ui/label';
import { Text } from '@datum-cloud/datum-ui/typography';
import { PlusIcon } from 'lucide-react';
import { useState } from 'react';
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
  allowedProfiles: z.array(z.string(), { error: 'Choose at least one profile.' }).min(1, 'Choose at least one profile.'),
  // "<namespace>/<pool>", chosen from the pools that MachineCapacities carry.
  capacity: z
    .string({ error: 'Choose a capacity pool.' })
    .regex(/^[^/]+\/[^/]+$/, 'Choose a capacity pool.'),
  powerControl: z.boolean().optional(),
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
        No profiles yet. Create one on the Profiles tab first.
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

export interface CapacityPool { namespace: string; pool: string; count: number }

// The pools that existing MachineCapacities carry, with how many each holds.
// An offering picks one of these, so a typo cannot select nothing. An edited
// offering's own pool stays a choice even when no capacity carries it, or
// capacity cannot be read (its count is then unknown).
export function capacityPools(capacities: OfferingCapacities, current?: { namespace?: string; pool?: string }): CapacityPool[] {
  const pools = new Map<string, CapacityPool>();
  if (current?.namespace && current.pool) {
    pools.set(`${current.namespace}/${current.pool}`, { namespace: current.namespace, pool: current.pool, count: Array.isArray(capacities) ? 0 : NaN });
  }
  for (const c of Array.isArray(capacities) ? capacities : []) {
    if (!c.pool || !c.namespace) continue;
    const key = `${c.namespace}/${c.pool}`;
    pools.set(key, { namespace: c.namespace, pool: c.pool, count: (pools.get(key)?.count ?? 0) + 1 });
  }
  return [...pools.values()].sort((a, b) => a.pool.localeCompare(b.pool) || a.namespace.localeCompare(b.namespace));
}

function PoolChoices({ capacities, offering }: { capacities: OfferingCapacities; offering?: MachineOffering }) {
  const pools = capacityPools(capacities, offering && { namespace: offering.capacityNamespace, pool: offering.capacityPool });
  if (!pools.length) {
    return (
      <Text as="p" textColor="muted">
        {capacities === 'unknown' ? 'Capacity pools are unknown: capacity could not be read.' : 'No capacity carries a pool label yet.'}
      </Text>
    );
  }
  // The namespace shows only when two namespaces share a pool name.
  const shared = (pool: string) => pools.filter((p) => p.pool === pool).length > 1;
  return (
    <Form.Select placeholder="Choose a pool">
      {pools.map((p) => (
        <Form.SelectItem key={`${p.namespace}/${p.pool}`} value={`${p.namespace}/${p.pool}`}>
          {p.pool}{shared(p.pool) ? ` (${p.namespace})` : ''} · {Number.isNaN(p.count) ? '?' : p.count}
        </Form.SelectItem>
      ))}
    </Form.Select>
  );
}

function OfferingFields({ offering, capacities, error }: { offering?: MachineOffering; capacities: OfferingCapacities; error: Error | null }) {
  const { data: profiles } = useMachineProfiles();
  return (
    <div className="space-y-4 px-5" data-testid="fleet-plugin-offering-form">
      {error && (
        <Alert variant="destructive">
          <AlertDescription>{error.message}</AlertDescription>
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
      <Form.Field name="allowedProfiles" label="Profiles" required>
        <ProfileChoices profiles={profiles} offering={offering} />
      </Form.Field>
      <Form.Field name="capacity" label="Capacity pool" required>
        <PoolChoices capacities={capacities} offering={offering} />
      </Form.Field>
      <Form.Field name="powerControl">
        <Form.Checkbox label="Let consumers turn machines on and off" />
      </Form.Field>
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
export function CreateOfferingDialog({ capacities }: { capacities: OfferingCapacities }) {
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
          open={open}
          onOpenChange={setOpenAndReset}
          title="Create an offering"
          schema={createOfferingSchema}
          defaultValues={{ powerControl: true }}
          onSubmit={async (values) => void (await mutation.mutateAsync(toRawMachineOffering(values)))}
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
}: {
  offering: MachineOffering | undefined;
  capacities: OfferingCapacities;
  onClose: () => void;
}) {
  const mutation = usePatchMachineOffering();
  const close = () => {
    mutation.reset();
    onClose();
  };
  return (
    <ConformAdapter>
      <Form.Dialog
        // Remount per offering and version so defaults never carry over.
        key={`${offering?.name}/${offering?.resourceVersion}`}
        open={!!offering}
        onOpenChange={(open) => !open && close()}
        title={`Edit ${offering?.label ?? ''}`}
        schema={editOfferingSchema}
        defaultValues={offering && { displayName: offering.displayName, capacity: currentCapacity(offering), powerControl: offering.powerControl }}
        onSubmit={async (values) => {
          if (offering) await mutation.mutateAsync({ name: offering.name, patch: offeringPatch(offering, values) });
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
