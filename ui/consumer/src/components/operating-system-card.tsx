import { RefreshFailed } from './states';
import {
  canCancel,
  installAction,
  isAllocationOnly,
  isReleaseBlocked,
  namedInstall,
  predecessorOf,
  type Install,
  type Login,
} from '../installs';
import { INSTALLS_OFFERED } from '../install-switch';
import { ApiError, useCancelInstall } from '../lib/api';
import { hasServer, type MachineDetail } from '../types';
import type { InstallRequest } from './install-dialog';
import {
  readInstallationOutcome,
  readInstallationSteps,
  readInstallationWaiting,
  type OsStatusView,
  type OutcomeView,
} from '../../../shared/machine-status';
import { formatDuration } from '../../../shared/time';
import {
  CommandSnippet,
  LastInstall,
  OperationOutcome,
  OperationSteps,
  OsStatus,
  stepsProps,
  TipContent,
  useNow,
  When,
} from '../../../shared/ui';
import { ERASE_STEP_WORDS, INSTALL_WORDS } from '../../../shared/wording';
import { Button } from '@datum-cloud/datum-ui/button';
import { Card, CardContent } from '@datum-cloud/datum-ui/card';
import { Icon } from '@datum-cloud/datum-ui/icons';
import { toast } from '@datum-cloud/datum-ui/toast';
import { DownloadIcon, RotateCcwIcon } from 'lucide-react';
import type { ReactNode } from 'react';
import { useParams } from 'react-router';

const WORDS = INSTALL_WORDS;

function Muted({ children }: { children: ReactNode }) {
  return <span className="text-muted-foreground text-sm">{children}</span>;
}

function Heading({ children }: { children: ReactNode }) {
  return <h2 className="min-w-0 text-base font-semibold wrap-anywhere">{children}</h2>;
}

function Row({ children }: { children: ReactNode }) {
  return <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1">{children}</div>;
}

// Both come from a Login, which has passed toLogin, so the commands hold only a
// plain user name and an IP address.
function LoginLines({ user, address, reinstalled }: Required<Login> & { reinstalled: boolean }) {
  return (
    <div className="fleet-slot-login flex min-w-0 flex-col gap-3" data-testid="fleet-plugin-os-login">
      <CommandSnippet command={`ssh ${user}@${address}`} note={WORDS.addressNote} />
      {reinstalled && <CommandSnippet command={`ssh-keygen -R ${address}`} note={WORDS.hostKeyNote} />}
    </div>
  );
}

// Why nothing can be installed on a server with nothing on it.
const noneWords = (machine: MachineDetail) => (!INSTALLS_OFFERED && !machine.deletingSince ? WORDS.off : undefined);

/** How the last attempt ended, as text: the outcome, its cause and the disk. */
function LastAttempt({ outcome, now }: { outcome: OutcomeView; now: number }) {
  return (
    <div className="flex min-w-0 flex-col gap-1 text-sm" data-testid="fleet-plugin-os-last-attempt">
      <Row>
        <OperationOutcome outcome={outcome} icon />
        {outcome.endedAt && (
          <Muted>
            <When at={outcome.endedAt} form="relative" now={now} />
          </Muted>
        )}
      </Row>
      {outcome.cause && <span>{outcome.cause}</span>}
      {outcome.disk && <span>{outcome.disk.sentence}</span>}
    </div>
  );
}

function failureTip(os: OsStatusView, outcome: OutcomeView | undefined, now: number) {
  const failure = os.lastFailure;
  if (!failure) return undefined;
  return (
    <TipContent title={failure.image ? `${failure.image.label} · ${failure.resultLabel}` : failure.resultLabel} time={failure.endedAt && <When at={failure.endedAt} form="absolute" now={now} />}>
      {outcome?.cause}
    </TipContent>
  );
}

function State({ machine, os, installs, offersInstall, now }: {
  machine: MachineDetail;
  os: OsStatusView;
  installs?: Install[];
  /** The slot has the button of a first install. */
  offersInstall: boolean;
  now: number;
}) {
  const attempt = namedInstall(machine, installs, os.attempt?.installation);
  const failed = namedInstall(machine, installs, os.lastFailure?.installation);
  const outcome = failed && readInstallationOutcome(failed.raw);
  if (os.state === 'NotInstalled' && offersInstall && !os.lastFailure) {
    return (
      <>
        <Heading>{WORDS.start}</Heading>
        <Muted>{WORDS.startNote}</Muted>
      </>
    );
  }
  const none = os.state === 'NotInstalled' ? noneWords(machine) : undefined;
  const steps = attempt && readInstallationSteps(attempt.raw.status?.progress, now);
  // An admitted install reads Installing before its first step: it may still
  // wait for the site, the server or the install before it, and says so.
  const waiting = os.state === 'Waiting' || !steps ? readInstallationWaiting(attempt?.raw) : undefined;
  const since = attempt?.createdAt ? now - Date.parse(attempt.createdAt) : NaN;
  return (
    <>
      <Row>
        <h2 className="sr-only">{WORDS.title}</h2>
        <OsStatus os={os} />
        {os.image?.build && (
          <Muted>
            <span title={os.image.name}>{os.image.build}</span>
          </Muted>
        )}
        {os.lastFailure && <LastInstall result={os.lastFailure.result} tip={failureTip(os, outcome, now)} />}
      </Row>
      {os.state === 'Installed' && os.current?.installedAt && (
        <Muted>
          {WORDS.installed} <When at={os.current.installedAt} form="relative" now={now} />
        </Muted>
      )}
      {waiting?.message && (
        <Row>
          <Muted>{waiting.message}</Muted>
          {Number.isFinite(since) && since >= 0 && <Muted>{WORDS.soFar(formatDuration(since))}</Muted>}
        </Row>
      )}
      {none && <Muted>{none}</Muted>}
      {/* The chip already says Erasing; the step adds what comes before and after. */}
      {machine.eraseStep && os.state === 'Erasing' && machine.eraseStep !== ERASE_STEP_WORDS.Erasing.customer && <Muted>{machine.eraseStep}</Muted>}
      {steps && (os.state === 'Installing' || os.state === 'Reinstalling') && <OperationSteps {...stepsProps(steps)} now={now} label={WORDS.title} />}
      {outcome && <LastAttempt outcome={outcome} now={now} />}
    </>
  );
}

function CancelButton({ install }: { install: Install }) {
  const { projectId } = useParams<{ projectId: string }>();
  const mutation = useCancelInstall(projectId);
  const cancel = async () => {
    try {
      await mutation.mutateAsync({ name: install.name, uid: install.uid, resourceVersion: install.resourceVersion });
      toast.success(WORDS.cancel.done);
    } catch (error) {
      const status = error instanceof ApiError ? error.status : undefined;
      // Already gone is what was asked for.
      if (status === 404) toast.success(WORDS.cancel.done);
      else if (status === 409) toast.error(WORDS.cancel.changed);
      else toast.error(status === 403 ? WORDS.cancel.forbidden : WORDS.cancel.failed);
    }
  };
  return (
    <Button
      type="quaternary"
      theme="outline"
      size="xs"
      htmlType="button"
      loading={mutation.isPending}
      disabled={mutation.isPending}
      onClick={() => void cancel()}>
      {WORDS.actions.cancel}
    </Button>
  );
}

// What the button opens the dialog with. The predecessor is taken here, when
// the dialog opens: read at submit, it could name an install that finished in
// between, and Fleet would then erase that one instead of refusing.
function requestFor(machine: MachineDetail, installs: Install[] | undefined): Omit<InstallRequest, 'id'> {
  const os = machine.os;
  const last = namedInstall(machine, installs, os?.lastFailure?.installation ?? os?.current?.installation);
  return {
    machineName: machine.name,
    machineUID: machine.uid,
    predecessor: predecessorOf(machine),
    image: last?.image,
    keys: last?.keys ?? [],
  };
}

function Action({
  machine,
  installs,
  onInstall,
}: {
  machine: MachineDetail;
  installs?: Install[];
  onInstall: (request: Omit<InstallRequest, 'id'>) => void;
}) {
  if (machine.os?.state === 'Waiting') {
    const attempt = namedInstall(machine, installs, machine.os.attempt?.installation);
    return !machine.deletingSince && attempt && canCancel(attempt) ? <CancelButton install={attempt} /> : null;
  }
  const action = installAction(machine, installs);
  if (!action) return null;
  const first = action === 'install';
  return (
    <Button
      type={first ? 'primary' : 'quaternary'}
      theme={first ? 'solid' : 'outline'}
      size="small"
      htmlType="button"
      icon={<Icon icon={first ? DownloadIcon : RotateCcwIcon} size={14} />}
      onClick={() => onInstall(requestFor(machine, installs))}>
      {WORDS.actions[action]}
    </Button>
  );
}

/**
 * The machine's operating system, as the Machine's own OS status says, with
 * the steps of the install that runs and how the last one ended. A failed
 * read of the installs leaves the status and offers nothing.
 */
export function OperatingSystemSlot({
  machine,
  installs,
  failed,
  onRetry,
  onInstall,
}: {
  machine: MachineDetail;
  /** Absent until read, and when the read was refused. */
  installs?: Install[];
  /** The latest read of the installs failed. */
  failed: boolean;
  onRetry: () => void;
  onInstall: (request: Omit<InstallRequest, 'id'>) => void;
}) {
  const now = useNow(10_000);
  const os = machine.os;
  const read = failed ? undefined : installs;
  const offersInstall = !!read && installAction(machine, read) === 'install';
  const current = os?.state === 'Installed' ? namedInstall(machine, installs, os.current?.installation) : undefined;
  const { user, address } = current?.login ?? {};
  const blocked = isReleaseBlocked(machine);
  // Fleet keeps no OS status of a server held only as an allocation, where it installs nothing.
  const unavailable = !os && hasServer(machine) && isAllocationOnly(machine);
  // The server card says that there is no server, so the slot does not.
  if ((!os || !hasServer(machine)) && !blocked && !unavailable) return null;
  return (
    <Card
      size="sm"
      role="region"
      aria-label={WORDS.title}
      className={offersInstall ? 'fleet-next' : undefined}
      data-testid="fleet-plugin-os-card"
      data-state={os?.state}>
      <CardContent className="flex flex-col gap-3">
        {blocked && <span className="text-sm">{WORDS.releaseBlocked}</span>}
        {unavailable && <Muted>{WORDS.unavailable}</Muted>}
        {os && (
          <div className="flex flex-wrap items-center justify-between gap-x-6 gap-y-4">
            <div className="fleet-slot-state flex min-w-0 flex-col gap-2" data-login={address ? os.state : undefined}>
              <State machine={machine} os={os} installs={installs} offersInstall={offersInstall} now={now} />
              {os.state === 'Installed' && current && !user && <Muted>{WORDS.loginMissing}</Muted>}
              {user && !address && <Muted>{WORDS.loginNoAddress(user)}</Muted>}
            </div>
            {user && address && <LoginLines user={user} address={address} reinstalled={!!current?.replaces} />}
            {!failed && <Action machine={machine} installs={read} onInstall={onInstall} />}
          </div>
        )}
        {failed && <RefreshFailed what={WORDS.refreshWhat} onRetry={onRetry} />}
      </CardContent>
    </Card>
  );
}
