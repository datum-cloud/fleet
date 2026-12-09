import { keepOpen } from './offering-dialog';
import { readFailure } from '../lib/failure';
import { useProjectLocations } from '../lib/machines';
import { useProjectLabels } from '../lib/reservation';
import { locationProblem, machineFailure, machineResult, useCreateReservedMachine, type MachineTarget } from '../lib/reserved-machine';
import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { Dialog } from '@datum-cloud/datum-ui/dialog';
import { Form } from '@datum-cloud/datum-ui/form';
import { ConformAdapter } from '@datum-cloud/datum-ui/form/adapters/conform';
import { Text } from '@datum-cloud/datum-ui/typography';
import { useEffect, useRef } from 'react';
import { z } from 'zod';
import './capacity.css';

const NOTHING = z.object({});

// A clause as a sentence; a project's name keeps its own case.
const sentence = (clause: string) => `${clause.replace(/^the /, 'The ')}.`;

/**
 * Whether a Machine in the server's Location can be created in the project:
 * the project's Locations are read, and `problem` says in one sentence why
 * such a Machine could never bind (no Location on the server, none of that
 * name usable in the project, or the Locations unread). Nothing is read
 * while `project` is undefined.
 */
export function useServerLocation(project: string | undefined, location: string | undefined, projectLabel?: string): { settled: boolean; problem?: string } {
  const read = useProjectLocations(project && location ? project : undefined);
  if (!project) return { settled: false };
  if (!location) return { settled: true, problem: sentence(locationProblem(undefined, [])!) };
  if (read.isPending) return { settled: false };
  if (read.error) return { settled: true, problem: `Locations of ${projectLabel ?? project} could not be read: ${readFailure(read.error).reason}.` };
  const problem = locationProblem(location, read.data ?? [], projectLabel ?? project);
  return { settled: true, problem: problem && sentence(problem) };
}

/**
 * Creates the Machine of a reserved server that has none, in its project,
 * with the reserved-only class, a profile the server fits, and the server's
 * Location. The project's Locations are read when it opens; when the
 * project cannot use that Location the dialog says so and creates nothing.
 * `auto` runs the step once on its own, as after Open to project. A failure
 * stays in the dialog with its reason; nothing is undone.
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
  const projectLabel = useProjectLabels([target?.project])(target?.project ?? '');
  const location = useServerLocation(target?.project, target?.location, projectLabel);
  const create = useCreateReservedMachine();
  // Open to project continues here on its own once the Location is usable; once per opening.
  const started = useRef<string | undefined>(undefined);
  const close = () => {
    create.reset();
    started.current = undefined;
    onClose();
  };
  const run = async () => {
    if (!target) return;
    const outcome = await create.mutateAsync({ target });
    onDone?.(machineResult(outcome, target.label, projectLabel, false));
    close();
  };
  const key = target && `${target.project}/${target.capacity.namespace}/${target.capacity.name}`;
  useEffect(() => {
    if (!auto || !key || started.current === key || !location.settled || location.problem) return;
    started.current = key;
    run().catch(keepOpen);
  });
  const failure = create.error ? `Could not create the Machine: ${machineFailure(create.error)}.` : location.problem;
  return (
    <ConformAdapter>
      <Dialog open={!!target} onOpenChange={(open) => !open && !create.isPending && close()}>
        <Dialog.Content className="fleet-dialog w-full focus:ring-0 focus:outline-none sm:max-w-lg">
          <Form.Root key={key} schema={NOTHING} mode="onSubmit" onSubmit={() => run()} onError={keepOpen} isSubmitting={create.isPending} className="space-y-0">
            <Dialog.Header title={`Deliver a machine to ${target?.label ?? ''}`} className="border-b" />
            <Dialog.Body className="space-y-0">
              <div className="space-y-4 px-5" data-testid="fleet-plugin-create-machine-form">
                {failure && (
                  <Alert variant="destructive" data-testid="fleet-plugin-create-machine-failed">
                    <AlertDescription>{failure}</AlertDescription>
                  </Alert>
                )}
                {target && (
                  <Text as="p" className="fleet-register-effect" data-testid="fleet-plugin-create-machine-effect">
                    {`Creates a Machine in ${projectLabel} from offering ${target.offering}, in ${target.location}.`}
                  </Text>
                )}
              </div>
            </Dialog.Body>
            <Dialog.Footer className="border-t">
              <Form.Button type="quaternary" theme="outline" onClick={close} disableOnSubmit>
                Cancel
              </Form.Button>
              <Form.Submit type="primary" disabled={!!location.problem || !location.settled || create.isPending} loading={create.isPending}>
                {!location.settled ? 'Reading…' : create.isPending ? 'Delivering…' : 'Deliver'}
              </Form.Submit>
            </Dialog.Footer>
          </Form.Root>
        </Dialog.Content>
      </Dialog>
    </ConformAdapter>
  );
}
