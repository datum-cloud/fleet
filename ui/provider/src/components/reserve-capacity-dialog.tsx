import { PLUGIN_ID, PROVIDER_PROJECT } from '../lib/api';
import { customerProjects, useProjectLabels, useReserveCapacity } from '../lib/reservation';
import type { CapacityRow } from '../types';
import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { Button } from '@datum-cloud/datum-ui/button';
import { Form } from '@datum-cloud/datum-ui/form';
import { ConformAdapter } from '@datum-cloud/datum-ui/form/adapters/conform';
import { useQuery } from '@tanstack/react-query';
import { z } from 'zod';

const schema = z.object({ project: z.string({ error: 'Choose a project.' }).min(1, 'Choose a project.') });

/** Reserves one capacity for a project, or clears its reservation. Projects are written by resource name. */
export function ReserveCapacityDialog({ capacity, onClose }: { capacity: CapacityRow | undefined; onClose: () => void }) {
  const projects = useQuery({ queryKey: [PLUGIN_ID, 'metal-customers', PROVIDER_PROJECT], queryFn: customerProjects, enabled: !!capacity, retry: false });
  const label = useProjectLabels(projects.data ?? []);
  const reservation = useReserveCapacity();
  const close = () => {
    reservation.reset();
    onClose();
  };
  const save = (project?: string) => capacity && reservation.mutate({ capacity, project }, { onSuccess: close });
  const error = reservation.error ?? projects.error;
  return (
    <ConformAdapter>
      <Form.Dialog
        key={`${capacity?.namespace}/${capacity?.name}`}
        open={!!capacity}
        onOpenChange={(open) => !open && close()}
        title={`Reserve ${capacity?.label ?? ''}`}
        schema={schema}
        defaultValues={{ project: capacity?.reservedFor }}
        onSubmit={(values) => save(values.project)}
        loading={reservation.isPending}
        submitText="Reserve"
        submitTextLoading="Saving..."
        className="w-full focus:ring-0 focus:outline-none sm:max-w-lg">
        <div className="space-y-4 px-5" data-testid="fleet-plugin-reserve-capacity-form">
          {error && (
            <Alert variant="destructive">
              <AlertDescription>{error.message}</AlertDescription>
            </Alert>
          )}
          <Form.Field name="project" label="Project" required>
            <Form.Select placeholder={projects.isPending ? 'Loading…' : 'Choose a project'}>
              {[...(projects.data ?? [])].sort((a, b) => label(a).localeCompare(label(b))).map((name) => (
                <Form.SelectItem key={name} value={name}>
                  {label(name)}
                </Form.SelectItem>
              ))}
            </Form.Select>
          </Form.Field>
          {capacity?.reservedFor && (
            <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link" disabled={reservation.isPending} onClick={() => save()}>
              Clear reservation
            </Button>
          )}
        </div>
      </Form.Dialog>
    </ConformAdapter>
  );
}
