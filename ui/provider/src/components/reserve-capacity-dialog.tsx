import type { CapacityTableRow, ReservationMode } from './capacity-table';
import { writeFailure } from '../lib/failure';
import { CapacityStateBadge } from './status-badge';
import { PLUGIN_ID, PROVIDER_PROJECT, useMachineOfferings, useOfferingAssignments } from '../lib/api';
import { projectHasOfferingFor } from '../lib/offerings';
import { customerProjects, useProjectLabelState, useReserveCapacity } from '../lib/reservation';
import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { Form } from '@datum-cloud/datum-ui/form';
import { ConformAdapter } from '@datum-cloud/datum-ui/form/adapters/conform';
import { Text } from '@datum-cloud/datum-ui/typography';
import { useQuery } from '@tanstack/react-query';
import { TriangleAlert } from 'lucide-react';
import { Link, useParams } from 'react-router';
import { z } from 'zod';

const CHOOSE = 'Choose a project.';
const chooseSchema = z.object({ project: z.string({ error: CHOOSE }).optional() }).refine((values) => !!values.project, { path: ['project'], message: CHOOSE });
const releaseSchema = z.object({ project: z.string().optional() });

// What a reservation does, true to Fleet's allocator: it narrows who can be
// given the server and grants nothing by itself. Shown before a project is
// chosen; once one is, a project without an Active assignment of an offering
// for the server's pool is flagged, with the Offerings tab one click away.
function Effect({ mode, capacity, label }: { mode: ReservationMode; capacity: CapacityTableRow; label: (name: string) => string }) {
  const project = Form.useWatch<string>('project');
  const { slug } = useParams();
  const offerings = useMachineOfferings();
  const assignments = useOfferingAssignments();
  if (mode === 'release') {
    return <Text as="p" className="fleet-register-effect" data-testid="fleet-plugin-reserve-effect">Any project with an offering for this pool can use the server again.</Text>;
  }
  const who = project ? `Only ${label(project)}` : 'Only this project';
  const covered = project ? projectHasOfferingFor(capacity, project, offerings.data, assignments.data) : undefined;
  return (
    <>
      <Text as="p" className="fleet-register-effect" data-testid="fleet-plugin-reserve-effect">
        {who} can use the server. The project still needs an offering assigned for this pool, and takes the server when it creates a Machine.
      </Text>
      {covered === false && (
        <p className="fleet-reserve-warning" data-testid="fleet-plugin-reserve-no-offering">
          <TriangleAlert size={14} aria-hidden="true" />
          No active offering for {capacity.pool ?? 'this server'} is assigned to this project.{' '}
          <Link className="fleet-link" to={`/plugins/${slug}/offerings`}>Offerings</Link>
        </p>
      )}
    </>
  );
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
              <AlertDescription>{writeFailure(error).reason}</AlertDescription>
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
          {capacity && <Effect mode={mode} capacity={capacity} label={labels.label} />}
        </div>
      </Form.Dialog>
    </ConformAdapter>
  );
}
