import type { CapacityTableRow, ReservationMode } from './capacity-table';
import { CapacityStateBadge } from './status-badge';
import { PLUGIN_ID, PROVIDER_PROJECT } from '../lib/api';
import { customerProjects, useProjectLabelState, useReserveCapacity } from '../lib/reservation';
import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { Form } from '@datum-cloud/datum-ui/form';
import { ConformAdapter } from '@datum-cloud/datum-ui/form/adapters/conform';
import { Text } from '@datum-cloud/datum-ui/typography';
import { useQuery } from '@tanstack/react-query';
import { z } from 'zod';

const CHOOSE = 'Choose a project.';
const chooseSchema = z.object({ project: z.string({ error: CHOOSE }).optional() }).refine((values) => !!values.project, { path: ['project'], message: CHOOSE });
const releaseSchema = z.object({ project: z.string().optional() });

// What the write will do, in one line, for the project chosen so far.
function Effect({ mode, label }: { mode: ReservationMode; label: (name: string) => string }) {
  const project = Form.useWatch<string>('project');
  const text = mode === 'release'
    ? 'Any project granted its pool can then allocate this server.'
    : project ? `Only ${label(project)} can allocate this server.` : 'Only the chosen project can allocate this server.';
  return <Text as="p" className="fleet-register-effect" data-testid="fleet-plugin-reserve-effect">{text}</Text>;
}

const TITLE: Record<ReservationMode, string> = { reserve: 'Reserve', change: 'Change reservation of', release: 'Release reservation of' };
const SUBMIT: Record<ReservationMode, string> = { reserve: 'Reserve', change: 'Save', release: 'Release' };

/**
 * Reserves one server for a project, moves its reservation, or releases it.
 * The server's state shows beside the one line that says what the write
 * does. A server a Machine uses can be reserved only for that Machine's
 * project. Projects are listed once their labels have answered and are
 * written by resource name.
 */
export function ReserveCapacityDialog({ capacity, mode = 'reserve', onClose }: { capacity: CapacityTableRow | undefined; mode?: ReservationMode; onClose: () => void }) {
  const choosing = mode !== 'release';
  const only = capacity?.reservation.only;
  const projects = useQuery({ queryKey: [PLUGIN_ID, 'metal-customers', PROVIDER_PROJECT], queryFn: customerProjects, enabled: !!capacity && choosing && !only, retry: false });
  const names = only ? [only] : (projects.data ?? []).filter((name) => mode !== 'change' || name !== capacity?.reservedFor);
  const labels = useProjectLabelState([...names, capacity?.reservedFor]);
  const reservation = useReserveCapacity();
  const close = () => {
    reservation.reset();
    onClose();
  };
  const save = (project?: string) => capacity && reservation.mutate({ capacity, project }, { onSuccess: close });
  const error = reservation.error ?? (choosing && !only ? projects.error : null);
  const loading = choosing && !only && (projects.isPending || labels.pending);
  return (
    <ConformAdapter>
      <Form.Dialog
        key={`${capacity?.namespace}/${capacity?.name}/${mode}`}
        open={!!capacity}
        onOpenChange={(open) => !open && close()}
        title={`${TITLE[mode]} ${capacity?.label ?? ''}`}
        schema={choosing ? chooseSchema : releaseSchema}
        defaultValues={{ project: choosing ? only : undefined }}
        onSubmit={(values) => save(choosing ? values.project : undefined)}
        loading={reservation.isPending}
        submitType={mode === 'release' ? 'danger' : 'primary'}
        submitText={SUBMIT[mode]}
        submitTextLoading="Saving..."
        className="w-full focus:ring-0 focus:outline-none sm:max-w-lg">
        <div className="space-y-4 px-5" data-testid="fleet-plugin-reserve-capacity-form">
          {error && (
            <Alert variant="destructive">
              <AlertDescription>{error.message}</AlertDescription>
            </Alert>
          )}
          {capacity && (
            <div className="flex flex-wrap items-center gap-2">
              <CapacityStateBadge state={capacity.state} />
              {capacity.reservedFor && <Text textColor="muted">Reserved for {labels.label(capacity.reservedFor)}</Text>}
            </div>
          )}
          {choosing && (
            <Form.Field name="project" label="Project" required>
              <Form.Select placeholder={loading ? 'Loading…' : 'Choose a project'} disabled={loading || !names.length}>
                {!loading &&
                  [...names].sort((a, b) => labels.label(a).localeCompare(labels.label(b))).map((name) => (
                    <Form.SelectItem key={name} value={name}>
                      {labels.label(name)}
                    </Form.SelectItem>
                  ))}
              </Form.Select>
            </Form.Field>
          )}
          <Effect mode={mode} label={labels.label} />
        </div>
      </Form.Dialog>
    </ConformAdapter>
  );
}
