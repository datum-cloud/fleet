import { InstallDialog, type InstallRequest } from '../components/install-dialog';
import { dayFormat, Details, History } from '../components/machine-facts';
import { MachineStatusChip } from '../components/machine-status';
import { MachinesPage, usePluginBase } from '../components/machines-page';
import { OperatingSystemSlot } from '../components/operating-system-card';
import { PowerDialog, PowerMenu, PowerRequestNote, RestartDialog } from '../components/power-dialog';
import { Readings } from '../components/readings';
import { RELEASE_ICON, ReleaseDialog } from '../components/release-dialog';
import { ServerCard } from '../components/server-card';
import { ErrorOrRestrictedState, LoadingState, RefreshFailed } from '../components/states';
import { machineHistory } from '../history';
import { canInstall, hasRunningJob, installAction, loginOf, osView } from '../installs';
import { ApiError, useCatalog, useImages, useInstalls, useMachine } from '../lib/api';
import { machineChip } from '../machine-chip';
import { hasServer, serverGone, type CatalogOffering, type MachineDetail as MachineDetailModel } from '../types';
import type { PowerState } from '../../../shared/fleet-api';
import { MACHINE_PAGE_WORDS } from '../../../shared/wording';
import { Button } from '@datum-cloud/datum-ui/button';
import { DateTime } from '@datum-cloud/datum-ui/date-time';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from '@datum-cloud/datum-ui/dropdown';
import { EmptyContent } from '@datum-cloud/datum-ui/empty-content';
import { Icon } from '@datum-cloud/datum-ui/icons';
import { EllipsisIcon } from 'lucide-react';
import { useRef, useState, type Ref } from 'react';
import { useParams } from 'react-router';

const WORDS = MACHINE_PAGE_WORDS;

// Where it is, and since when it is the customer's. The Bound condition's time
// is only its last change, so it counts only while Bound is True.
function Subline({ machine }: { machine: MachineDetailModel }) {
  const bound = machine.conditions.find((c) => c.type === 'Bound');
  const since = bound?.status === 'True' && !serverGone(machine) ? bound.lastTransitionTime : undefined;
  const date = machine.deletingSince ?? since;
  return (
    <span className="text-muted-foreground text-sm">
      {machine.placement ?? machine.location}
      {date && (
        <>
          {` · ${machine.deletingSince ? WORDS.releasingSince : WORDS.dedicatedSince} `}
          <DateTime date={date} variant="absolute" format={dayFormat(date, 'MMMM')} />
        </>
      )}
    </span>
  );
}

function MoreMenu({ buttonRef, onRelease }: { buttonRef: Ref<HTMLButtonElement>; onRelease: () => void }) {
  return (
    <DropdownMenu modal={false}>
      <DropdownMenuTrigger ref={buttonRef} asChild>
        <Button
          type="quaternary"
          theme="outline"
          size="small"
          htmlType="button"
          data-testid="fleet-plugin-more-menu"
          icon={<Icon icon={EllipsisIcon} size={14} />}>
          {WORDS.menus.more}
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end">
        <DropdownMenuItem variant="destructive" onSelect={onRelease}>
          <Icon icon={RELEASE_ICON} size={14} />
          {WORDS.menus.release}
        </DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

// Power shows only for a machine Fleet has given a server, in a class that
// allows power control, and not while it is being released.
function canPower(machine: MachineDetailModel, offerings: CatalogOffering[] | undefined): boolean {
  if (machine.deletingSince || !machine.assigned || !hasServer(machine)) return false;
  return !!offerings?.find((o) => o.className === machine.machineClass)?.powerControl;
}

export default function MachineDetail() {
  const { projectId, machineName } = useParams<{ projectId: string; machineName: string }>();
  const base = usePluginBase();
  const { data, isLoading, error, refetch } = useMachine(projectId, machineName);
  const { data: offerings } = useCatalog(projectId);
  const installsRead = useInstalls(projectId, machineName);
  const { data: images } = useImages(projectId);
  const [releasing, setReleasing] = useState(false);
  // The state the open power dialog asks for, fixed when it opens.
  const [powering, setPowering] = useState<PowerState>();
  const [restarting, setRestarting] = useState(false);
  const powerButton = useRef<HTMLButtonElement>(null);
  const moreButton = useRef<HTMLButtonElement>(null);
  const notFound = error instanceof ApiError && error.status === 404;
  const restricted = error instanceof ApiError && error.status === 403;
  // A failed refresh keeps the last read. A 403 or 404 is an answer, not a failed read.
  const machine = notFound || restricted ? undefined : data;
  // A 403 is an answer: what was read before it no longer counts.
  const installsRefused = installsRead.error instanceof ApiError && installsRead.error.status === 403;
  const installs = installsRefused ? undefined : installsRead.data;
  const view = machine && installs && osView(machine, installs);
  const installing = view?.state.kind === 'installing';
  const installRunning = !!machine && !!installs && hasRunningJob(machine, installs);

  // Only an install sets the address. Without one on offer or on its way, none is to come.
  const addressComing =
    !!machine &&
    !!view &&
    !installsRead.error &&
    (installAction(machine, view) === 'install' ||
      (canInstall(machine) && (view.state.kind === 'waiting' || view.state.kind === 'installing')));

  // The request stays while the dialog closes. It is dropped when the page
  // would no longer offer it, such as once the machine is being released.
  const [request, setRequest] = useState<InstallRequest>();
  const [requestOpen, setRequestOpen] = useState(false);
  const requestStands = !!machine && canInstall(machine) && request?.machineName === machine.name && request.machineUID === machine.uid;
  // Closed for good, so none comes back by itself when the machine changes again.
  if (requestOpen && !requestStands) setRequestOpen(false);
  const noPower = installing || (!!machine && !hasServer(machine));
  if (noPower && restarting) setRestarting(false);
  if (noPower && powering) setPowering(undefined);

  return (
    <MachinesPage
      testId="fleet-plugin-machine-detail"
      title={machineName ?? 'Machine'}
      crumbs={[{ label: 'Machines', href: base }, { label: machineName ?? '' }]}
      status={machine && <MachineStatusChip chip={machineChip(machine, view, !installsRead.error)} />}
      description={
        machine && (
          <>
            <Subline machine={machine} />
            {hasServer(machine) && <PowerRequestNote machine={machine} />}
          </>
        )
      }
      // Console waits for the brokered session API (docs/enhancements/metal-cli).
      // Install and Reinstall are in the operating system slot.
      actions={
        machine &&
        !machine.deletingSince && (
          <div className="flex shrink-0 items-center gap-2">
            {canPower(machine, offerings) && (
              <PowerMenu
                machine={machine}
                installing={installing}
                buttonRef={powerButton}
                onPower={setPowering}
                onRestart={() => setRestarting(true)}
              />
            )}
            <MoreMenu buttonRef={moreButton} onRelease={() => setReleasing(true)} />
          </div>
        )
      }>
      {isLoading && <LoadingState />}

      {notFound && (
        <div data-testid="fleet-plugin-machine-not-found">
          <EmptyContent
            title="Machine not found"
            subtitle="It may have been released, or the name is wrong."
            className="w-full"
          />
        </div>
      )}

      {!isLoading && error && !notFound && !machine && (
        <ErrorOrRestrictedState
          error={error}
          errorTitle="Couldn't load this machine"
          restrictedMessage="You don't have permission to view this machine."
          onRetry={() => void refetch()}
        />
      )}

      {machine && (
        <>
          {error && <RefreshFailed what="this machine" onRetry={() => void refetch()} />}
          <ServerCard machine={machine} login={view && loginOf(view)?.address} addressComing={addressComing} />
          <OperatingSystemSlot
            machine={machine}
            installs={installs}
            images={images}
            failed={!!installsRead.error}
            onRetry={() => void installsRead.refetch()}
            onInstall={(next) => {
              setRequest((last) => ({ ...next, id: (last?.id ?? 0) + 1 }));
              setRequestOpen(true);
            }}
          />
          {hasServer(machine) && <Readings machine={machine} />}
          <div className="grid items-start gap-4 lg:grid-cols-2">
            <Details machine={machine} />
            <History
              events={machineHistory(machine, installs, images)}
              installs={installsRead.error ? 'failed' : installs ? 'read' : 'loading'}
            />
          </div>
        </>
      )}

      <InstallDialog request={request} open={requestOpen} onOpenChange={setRequestOpen} />
      <ReleaseDialog
        name={releasing ? machine?.name : undefined}
        installRunning={installRunning}
        returnFocus={moreButton}
        onOpenChange={setReleasing}
      />
      <RestartDialog name={restarting ? machine?.name : undefined} returnFocus={powerButton} onOpenChange={setRestarting} />
      <PowerDialog
        name={powering ? machine?.name : undefined}
        state={powering ?? 'On'}
        power={machine}
        returnFocus={powerButton}
        onOpenChange={(open) => !open && setPowering(undefined)}
      />
    </MachinesPage>
  );
}
