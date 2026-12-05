import { FleetPage } from '../components/fleet-page';
import { MachineTable } from '../components/machine-table';
import { MachineDetail, ProjectView } from '../components/machine-views';
import { ErrorOrRestrictedState, LoadingState } from '../components/states';
import { PROVIDER_PROJECT } from '../lib/api';
import { useMachinesView } from '../lib/machines';
import { StatePopover } from '../components/state-popover';
import { readFailure } from '../lib/failure';
import { shortAge } from '../lib/machines';
import { Button } from '@datum-cloud/datum-ui/button';
import { EmptyContent } from '@datum-cloud/datum-ui/empty-content';
import { RefreshCw } from 'lucide-react';
import { useSearchParams } from 'react-router';

/**
 * The Machines tab (`machines`): every consumer project's Machines in one
 * table. `?project=` narrows it to one project's view, and `&namespace=` and
 * `&machine=` open one Machine (see lib/links.ts).
 */
export default function MachineList() {
  const view = useMachinesView();
  const [params] = useSearchParams();
  const project = params.get('project') ?? undefined;
  const machine = params.get('machine') ?? undefined;
  const namespace = params.get('namespace') ?? 'default';

  return (
    <FleetPage
      live
      testId="fleet-plugin-machine-list"
      actions={
        <>
          {view.stale && (
            <StatePopover
              label="Not current"
              attention="unavailable"
              reason={`The last refresh failed: ${readFailure(view.stale.error).reason}. Showing Machines as read ${shortAge(new Date(view.stale.since).toISOString())} ago.`}
              testId="fleet-plugin-stale"
            />
          )}
          <Button type="secondary" theme="borderless" size="icon" htmlType="button" aria-label="Refresh" onClick={view.refetch} icon={<RefreshCw size={16} aria-hidden="true" />} />
        </>
      }>
      {view.isLoading && <LoadingState />}

      {!view.isLoading && view.error && (
        <ErrorOrRestrictedState
          error={view.error}
          restrictedMessage={`You don't have permission to list the projects that consume Bare Metal in ${PROVIDER_PROJECT}.`}
          onRetry={view.refetch}
        />
      )}

      {!view.isLoading && !view.error && (
        project && machine ? (
          <MachineDetail view={view} project={project} namespace={namespace} name={machine} />
        ) : project ? (
          <ProjectView view={view} project={project} />
        ) : view.rows.length === 0 ? (
          <div data-testid="fleet-plugin-machine-empty">
            <EmptyContent title="No Machines" className="w-full" />
          </div>
        ) : (
          <MachineTable rows={view.rows} projects={view.projects.map((p) => p.project)} projectLabel={view.projectLabel} />
        )
      )}
    </FleetPage>
  );
}
