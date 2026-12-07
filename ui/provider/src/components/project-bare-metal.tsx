import { ProjectScope } from './machine-table';
import { MachinesRefresh } from './machine-views';
import { ErrorOrRestrictedState, LoadingState } from './states';
import { readFailure } from '../lib/failure';
import { useMachinesView, type MachinesView } from '../lib/machines';
import type { ReactNode } from 'react';
import { useParams } from 'react-router';
// The plugin's shared styles (links, states, tables), which FleetPage loads on the provider pages.
import './physical-inventory.css';
import './machines.css';

/**
 * A customer project's own Bare Metal page, mounted by the host under
 * `/customers/projects/:projectName/plugins/:slug/*`. The host shows the
 * project's header and navigation, so this draws no navigation of its own. It reads
 * only this project's Machines, beside the provider's own lists.
 */
export function ProjectBareMetal({ testId, children }: { testId: string; children: (view: MachinesView, project: string) => ReactNode }) {
  const { projectName = '' } = useParams();
  const view = useMachinesView(projectName);
  const consumer = view.projects.length > 0;
  return (
    <ProjectScope.Provider value={true}>
      <div data-testid={testId} className="flex min-w-0 flex-col gap-6 p-4 sm:p-6">
        <div className="fleet-project-head">
          <h1>Bare Metal</h1>
          {consumer && <div className="fleet-project-actions"><MachinesRefresh view={view} /></div>}
        </div>
        {view.isLoading && <LoadingState />}
        {!view.isLoading && view.error && (
          <ErrorOrRestrictedState error={view.error} restrictedMessage={readFailure(view.error).reason} onRetry={view.refetch} />
        )}
        {!view.isLoading && !view.error && (consumer ? children(view, projectName) : (
          <p className="fleet-project-empty" data-testid="fleet-plugin-project-not-consumer">Bare Metal is not enabled for this project</p>
        ))}
      </div>
    </ProjectScope.Provider>
  );
}
