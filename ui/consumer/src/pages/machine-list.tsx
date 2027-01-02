import { DeployDialog } from '../components/deploy-dialog';
import { AvailableProfiles, deployOptions, optionKey, type DeployOption } from '../components/deploy-options';
import { DocsLink } from '../components/docs-link';
import { MachineTable, machineRows, type MachineRow } from '../components/machine-table';
import { MachinesEmptyState } from '../components/machines-empty-state';
import { MachinesPage } from '../components/machines-page';
import { ReleaseDialog } from '../components/release-dialog';
import { ErrorOrRestrictedState, LoadingState, RefreshFailed } from '../components/states';
import { hasRunningJob } from '../installs';
import { ApiError, useCatalog, useMachines, useProjectInstalls, useStandingError } from '../lib/api';
import { Button } from '@datum-cloud/datum-ui/button';
import { Icon } from '@datum-cloud/datum-ui/icons';
import { PlusIcon } from 'lucide-react';
import { useCallback, useMemo, useState } from 'react';
import { useParams } from 'react-router';

// The dialog is closed, open with no profile chosen, or open on a profile card's.
type DeployState = { preset?: string } | undefined;

export default function MachineList() {
  const { projectId } = useParams<{ projectId: string; serviceSlug: string }>();
  const machinesRead = useMachines(projectId);
  const { data, refetch } = machinesRead;
  const error = useStandingError(machinesRead);
  // A failed refresh keeps the last list. A 403 is an answer, not a failed read.
  const machines = error instanceof ApiError && error.status === 403 ? undefined : data;
  // Only deploying needs the catalog, so a failed read leaves the list alone.
  const catalog = useCatalog(projectId);
  const catalogError = useStandingError(catalog);
  const catalogRefused = catalogError instanceof ApiError && catalogError.status === 403;
  const offerings = catalogRefused ? undefined : catalog.data;
  const options = deployOptions(offerings);
  const isEmpty = machines?.length === 0;
  // An empty list waits for the catalog, so the page doesn't say there is nothing to deploy and then offer some.
  const isLoading = (!machines && !error) || (isEmpty && !catalog.data && !catalogError);
  const [releasing, setReleasing] = useState<string>();
  // The statuses read the installs, as each Machine's page does; so does the Release dialog.
  const installsRead = useProjectInstalls(projectId);
  // A 403 is an answer: no installs, as on a Machine's page. Another failure keeps the last read, which is not current.
  const installsRefused = installsRead.error instanceof ApiError && installsRead.error.status === 403;
  const installs = installsRefused ? undefined : installsRead.data;
  const installsCurrent = !installsRead.error;
  const rows = useMemo(() => machines && machineRows(machines, installs, installsCurrent), [machines, installs, installsCurrent]);
  const releasingMachine = machines?.find((machine) => machine.name === releasing);
  const [deploy, setDeploy] = useState<DeployState>();
  const startRelease = useCallback((machine: MachineRow) => setReleasing(machine.name), []);
  const startDeploy = (option?: DeployOption) => setDeploy({ preset: option && optionKey(option) });

  return (
    <MachinesPage
      testId="fleet-plugin-machine-list"
      title="Machines"
      crumbs={[{ label: 'Machines' }]}
      actions={
        // Only with something to deploy, so not while the catalog loads or after it failed. The
        // button's height is kept either way, so the table doesn't move when the button appears.
        machines &&
        machines.length > 0 && (
          <div className="min-h-9">
            {options.length > 0 && (
              <Button
                type="primary"
                theme="solid"
                size="small"
                htmlType="button"
                className="w-full sm:w-auto"
                onClick={() => startDeploy()}>
                <Icon icon={PlusIcon} className="size-4" />
                Deploy machine
              </Button>
            )}
          </div>
        )
      }>
      {isLoading && <LoadingState />}

      {error && !machines && (
        <ErrorOrRestrictedState
          error={error}
          errorTitle="Couldn't load machines"
          restrictedMessage="You don't have permission to view this project's machines. Ask an organization owner for access."
          restrictedAction={<DocsLink type="secondary" theme="outline" size="small" />}
          onRetry={() => void refetch()}
        />
      )}

      {error && machines && <RefreshFailed what="machines" onRetry={() => void refetch()} />}

      {isEmpty && !isLoading && (
        <MachinesEmptyState
          offerings={offerings}
          onRetryOfferings={catalogError && !catalogRefused ? () => void catalog.refetch() : undefined}
          onDeploy={startDeploy}
        />
      )}

      {machines && machines.length > 0 && (
        <>
          <MachineTable machines={rows ?? []} onRelease={startRelease} />
          {offerings && <AvailableProfiles offerings={offerings} onDeploy={startDeploy} />}
        </>
      )}

      <DeployDialog
        open={!!deploy}
        options={options}
        preset={deploy?.preset}
        onOpenChange={(open) => !open && setDeploy(undefined)}
      />
      <ReleaseDialog
        name={releasing}
        installRunning={!!releasingMachine && !!installs && hasRunningJob(releasingMachine, installs)}
        onOpenChange={(open) => !open && setReleasing(undefined)}
      />
    </MachinesPage>
  );
}
