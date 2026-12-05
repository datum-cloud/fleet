import { ControlledFormSelect } from './form-select';
import { keepOpen } from './offering-dialog';
import { displayLabel } from '../lib/display-names';
import { useProjectLocations, type ProjectLocation } from '../lib/machines';
import { useProjectLabels } from '../lib/reservation';
import { machineFailure, machineResult, noLocation, useCreateReservedMachine, usableLocations, type MachineTarget } from '../lib/reserved-machine';
import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { Dialog } from '@datum-cloud/datum-ui/dialog';
import { Form } from '@datum-cloud/datum-ui/form';
import { ConformAdapter } from '@datum-cloud/datum-ui/form/adapters/conform';
import { Text } from '@datum-cloud/datum-ui/typography';
import { useEffect, useMemo, useRef } from 'react';
import { z } from 'zod';
import './capacity.css';

const CHOOSE_LOCATION = 'Choose a Location.';

/** A form schema whose Location is required only while `needed` says so. */
function locationSchema(needed: { current: boolean }) {
  return z.object({ location: z.string().optional() }).superRefine((values, context) => {
    if (needed.current && !values.location) context.addIssue({ code: 'custom', path: ['location'], message: CHOOSE_LOCATION });
  });
}

/**
 * The project's Locations a new Machine may name, and the one to use without
 * asking: the only one, or none while they are read or when there are several.
 */
export function useMachineLocations(project: string | undefined): { usable: ProjectLocation[]; only?: string; choose: boolean; none?: string; settled: boolean } {
  const read = useProjectLocations(project);
  const usable = useMemo(() => usableLocations(read.data ?? []), [read.data]);
  return {
    usable,
    only: usable.length === 1 ? usable[0].metadata.name : undefined,
    choose: usable.length > 1,
    /** Why none can be used: the project has none, or none is ready. */
    none: read.data && usable.length === 0 ? noLocation(read.data) : undefined,
    settled: !!project && !read.isPending,
  };
}

/** One select of the project's Locations, by display name; shown only when there is a choice. */
export function LocationField({ locations }: { locations: ProjectLocation[] }) {
  return (
    <Form.Field name="location" label="Location" required>
      <ControlledFormSelect placeholder="Choose a Location">
        {locations.map((location) => (
          <Form.SelectItem key={location.metadata.name} value={location.metadata.name}>
            {displayLabel(location)}
          </Form.SelectItem>
        ))}
      </ControlledFormSelect>
    </Form.Field>
  );
}

/**
 * Creates the Machine of a reserved server that has none, in its project,
 * with the reserved-only class and a profile the server fits. The project's
 * Locations are read when it opens; with several, the operator chooses one.
 * `auto` runs the step once on its own when nothing needs choosing, as after
 * Make usable. A failure stays in the dialog with its reason; nothing is
 * undone.
 */
export function CreateMachineDialog({
  target,
  auto = false,
  onClose,
  onDone,
}: {
  target: MachineTarget | undefined;
  auto?: boolean;
  onClose: () => void;
  onDone?: (result: string) => void;
}) {
  const locations = useMachineLocations(target?.project);
  const projectLabel = useProjectLabels([target?.project])(target?.project ?? '');
  const create = useCreateReservedMachine();
  const needed = useRef(false);
  needed.current = locations.choose;
  const schema = useMemo(() => locationSchema(needed), []);
  // Make usable continues here on its own once the Location needs no choice; once per opening.
  const started = useRef<string | undefined>(undefined);
  const close = () => {
    create.reset();
    started.current = undefined;
    onClose();
  };
  const run = async (location?: string) => {
    if (!target) return;
    const outcome = await create.mutateAsync({ target, location: location || locations.only });
    onDone?.(machineResult(outcome, target.label, projectLabel, false));
    close();
  };
  const key = target && `${target.project}/${target.capacity.namespace}/${target.capacity.name}`;
  useEffect(() => {
    if (!auto || !key || started.current === key || !locations.settled || locations.choose || locations.none) return;
    started.current = key;
    run().catch(keepOpen);
  });
  const blocked = locations.none ? `${locations.none[0].toUpperCase()}${locations.none.slice(1)}.` : undefined;
  const failure = create.error ? `Could not create the Machine: ${machineFailure(create.error)}.` : blocked;
  return (
    <ConformAdapter>
      <Dialog open={!!target} onOpenChange={(open) => !open && !create.isPending && close()}>
        <Dialog.Content className="fleet-dialog w-full focus:ring-0 focus:outline-none sm:max-w-lg">
          <Form.Root key={key} schema={schema} defaultValues={{ location: '' }} mode="onSubmit" onSubmit={(values: { location?: string }) => run(values.location)} onError={keepOpen} isSubmitting={create.isPending} className="space-y-0">
            <Dialog.Header title={`Create Machine for ${target?.label ?? ''}`} className="border-b" />
            <Dialog.Body className="space-y-0">
              <div className="space-y-4 px-5" data-testid="fleet-plugin-create-machine-form">
                {failure && (
                  <Alert variant="destructive" data-testid="fleet-plugin-create-machine-failed">
                    <AlertDescription>{failure}</AlertDescription>
                  </Alert>
                )}
                {locations.choose && <LocationField locations={locations.usable} />}
                {target && (
                  <Text as="p" className="fleet-register-effect" data-testid="fleet-plugin-create-machine-effect">
                    {`Creates a Machine in ${projectLabel} with class ${target.offering}.`}
                  </Text>
                )}
              </div>
            </Dialog.Body>
            <Dialog.Footer className="border-t">
              <Form.Button type="quaternary" theme="outline" onClick={close} disableOnSubmit>
                Cancel
              </Form.Button>
              <Form.Submit type="primary" disabled={!!blocked || !locations.settled || create.isPending} loading={create.isPending}>
                {!locations.settled ? 'Reading…' : create.isPending ? 'Creating…' : 'Create'}
              </Form.Submit>
            </Dialog.Footer>
          </Form.Root>
        </Dialog.Content>
      </Dialog>
    </ConformAdapter>
  );
}
