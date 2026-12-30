import { RefreshFailed } from './states';
import {
  installAction,
  installPlan,
  isAllocationOnly,
  isReleaseBlocked,
  isReleaseReported,
  namedInstall,
  predecessorOf,
  type Install,
  type Login,
} from '../installs';
import { newInstallName } from '../lib/api';
import { hasServer, type MachineDetail } from '../types';
import type { InstallRequest } from './install-dialog';
import {
  readInstallationOutcome,
  readInstallationSteps,
  readInstallationWaiting,
  type OsImageView,
  type OsStatusView,
  type OutcomeView,
} from '../../../shared/machine-status';
import { formatDuration } from '../../../shared/time';
import {
  CommandSnippet,
  LastInstall,
  OperationSteps,
  OsStatus,
  OutcomeFacts,
  stepsProps,
  TipContent,
  useNow,
  When,
  type OperationStep,
} from '../../../shared/ui';
import { ERASE_WORDS, INSTALL_STEP_WORDS, INSTALL_WORDS, OUTCOME_FACT_WORDS, type InstallStepKey } from '../../../shared/wording';
import { Button } from '@datum-cloud/datum-ui/button';
import { Card, CardContent } from '@datum-cloud/datum-ui/card';
import { Icon } from '@datum-cloud/datum-ui/icons';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { CheckIcon, DownloadIcon, RotateCcwIcon } from 'lucide-react';
import type { ReactNode } from 'react';

const WORDS = INSTALL_WORDS;

type Action = 'install' | 'reinstall' | 'retry';

function Muted({ children }: { children: ReactNode }) {
  return <span className="text-muted-foreground text-sm">{children}</span>;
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

/** The build in plain words, with the exact image in its tooltip. Nothing for an image without a build date. */
function Build({ image }: { image?: OsImageView }) {
  if (!image?.build) return null;
  return (
    <Tooltip message={<TipContent title={image.name} />}>
      <span className="text-muted-foreground cursor-default text-sm" tabIndex={0} data-testid="fleet-plugin-os-build">
        {image.build}
      </span>
    </Tooltip>
  );
}

/** What a reinstall changes: "1 Dec → 15 Dec build", or the image it replaces. */
function Change({ from, to }: { from?: OsImageView; to?: OsImageView }) {
  if (!from || !to) return <Build image={to} />;
  if (from.label !== to.label) return <Muted>{WORDS.replacesImage(from.label)}</Muted>;
  const day = (build?: string) => build?.replace(/ build$/, '');
  if (!from.build || !to.build || from.build === to.build) return <Build image={to} />;
  return (
    <Tooltip message={<TipContent title={`${from.name} → ${to.name}`} />}>
      <span className="text-muted-foreground cursor-default text-sm" tabIndex={0} data-testid="fleet-plugin-os-build">
        {WORDS.buildChange(day(from.build)!, day(to.build)!)}
      </span>
    </Tooltip>
  );
}

/** The five customer steps of an install that has none yet, all to come. */
const pendingSteps = (): OperationStep[] =>
  (Object.keys(INSTALL_STEP_WORDS) as InstallStepKey[]).map((name) => ({ label: INSTALL_STEP_WORDS[name].customer, state: 'Pending' }));

const elapsed = (from: string | undefined, now: number) => {
  const ms = from ? now - Date.parse(from) : NaN;
  return Number.isFinite(ms) && ms >= 0 ? WORDS.soFar(formatDuration(ms)) : undefined;
};

/** The install that waits or runs: its sentence while it waits, and its five steps. */
function Attempt({ os, attempt, now }: { os: OsStatusView; attempt?: Install; now: number }) {
  const steps = attempt && readInstallationSteps(attempt.raw.status?.progress, now);
  // An admitted install reads Installing before its first step: it may still
  // wait for the site, the server or the install before it, and says so.
  const waiting = os.state === 'Waiting' || !steps ? readInstallationWaiting(attempt?.raw) : undefined;
  const reinstall = os.state === 'Reinstalling';
  return (
    <>
      {waiting?.message && <Muted>{waiting.message}</Muted>}
      {attempt && (
        <OperationSteps
          {...(steps ? stepsProps(steps) : { steps: pendingSteps() })}
          now={now}
          label={reinstall ? WORDS.actions.reinstall : WORDS.title}
        />
      )}
    </>
  );
}

/** A release's erase: its four customer steps, and "Disks erased" only once the result proved it. */
function Erase({ machine, now }: { machine: MachineDetail; now: number }) {
  const erase = machine.erase;
  if (!erase) return null;
  return (
    <div className="flex min-w-0 flex-col gap-2" data-testid="fleet-plugin-os-erase">
      <OperationSteps {...stepsProps(erase.steps)} fold={false} now={now} label={ERASE_WORDS.title} />
      {erase.proven && (
        <span className="inline-flex items-center gap-1.5 text-sm" data-testid="fleet-plugin-disks-erased">
          <CheckIcon size={14} aria-hidden className="fleet-ok" />
          {ERASE_WORDS.proven}
        </span>
      )}
    </div>
  );
}

// What the button opens the dialog with. The predecessor is taken here, when
// the dialog opens: read at submit, it could name an install that finished in
// between, and Fleet would then erase that one instead of refusing.
function requestFor(action: Action, machine: MachineDetail, installs: Install[] | undefined): Omit<InstallRequest, 'id'> {
  const os = machine.os;
  const last = namedInstall(machine, installs, os?.lastFailure?.installation ?? os?.current?.installation);
  return {
    name: newInstallName(machine.name),
    action,
    machineName: machine.name,
    machineUID: machine.uid,
    osState: os?.state,
    predecessor: predecessorOf(machine),
    plan: installPlan(machine),
    image: last?.image,
    keys: last?.keys ?? [],
  };
}

/** One action, which opens the install dialog. */
function ActionControl({ action, machine, installs, onInstall }: {
  action: Action;
  machine: MachineDetail;
  installs?: Install[];
  onInstall: (request: Omit<InstallRequest, 'id'>) => void;
}) {
  const first = action === 'install';
  return (
    <Button
      type={first ? 'primary' : 'quaternary'}
      theme={first ? 'solid' : 'outline'}
      size="small"
      htmlType="button"
      data-testid="fleet-plugin-os-action"
      data-action={action}
      icon={<Icon icon={first ? DownloadIcon : RotateCcwIcon} size={14} />}
      onClick={() => onInstall(requestFor(action, machine, installs))}>
      {WORDS.actions[action]}
    </Button>
  );
}

/** Why Try again isn't offered, as one muted line under what the customer can do instead. */
function RetryRefused({ outcome }: { outcome: OutcomeView }) {
  return (
    <p className="text-muted-foreground m-0 text-xs" data-testid="fleet-plugin-retry-refused">
      {OUTCOME_FACT_WORDS.retryRefused(outcome.retry?.reason)}
    </p>
  );
}

/** How the last attempt ended: the ending once, its rows, what to do next, and its steps with the one it stopped at. */
function LastAttempt({ failed, image, outcome, next, now }: { failed: Install; image?: OsImageView; outcome: OutcomeView; next?: ReactNode; now: number }) {
  const steps = readInstallationSteps(failed.raw.status?.progress, now);
  const label = image?.label ?? failed.image;
  return (
    <OutcomeFacts
      outcome={outcome}
      now={now}
      label={WORDS.lastAttempt}
      subject={<span data-testid="fleet-plugin-os-last-image">{label}</span>}
      next={next}
      steps={steps && <OperationSteps {...stepsProps(steps)} now={now} label={WORDS.lastAttempt} />}
    />
  );
}

/**
 * The machine's operating system, as the Machine's own OS status says: the
 * state, the build, the steps of the install that waits or runs, how the last
 * one ended, the login, and what to do next. A failed read of the installs
 * leaves the status and offers nothing.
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
  const action = read ? installAction(machine, read) : undefined;
  const blocked = isReleaseBlocked(machine);
  // Fleet keeps no OS status of a server held only as an allocation, where it installs nothing.
  const unavailable = !os && hasServer(machine) && isAllocationOnly(machine);
  // Fleet withholds the OS status while it can't tell what the disk holds,
  // such as during a recovery, so the slot says so and offers nothing.
  const unreported = !os && hasServer(machine) && !unavailable && !blocked && !machine.deletingSince && !isReleaseReported(machine);
  // The server card says that there is no server, so the slot does not.
  if ((!os || !hasServer(machine)) && !blocked && !unavailable && !unreported) return null;

  const active = os?.state === 'Waiting' || os?.state === 'Installing' || os?.state === 'Reinstalling';
  const attempt = active ? namedInstall(machine, installs, os?.attempt?.installation) : undefined;
  const current = os?.state === 'Installed' ? namedInstall(machine, installs, os.current?.installation) : undefined;
  const lastFailed = os && !active ? namedInstall(machine, installs, os.lastFailure?.installation) : undefined;
  const outcome = lastFailed && readInstallationOutcome(lastFailed.raw);
  const start = os?.state === 'NotInstalled' && action === 'install' && !outcome;
  const { user, address } = current?.login ?? {};
  // A login is only for an install that took SSH keys.
  const keyed = !!current && current.keys.length > 0;

  const control = action && <ActionControl action={action} machine={machine} installs={read} onInstall={onInstall} />;
  // After a failure the Next row holds one thing, what the customer can do,
  // and a muted line saying why that is not Try again.
  const refused = !!outcome?.retry && !outcome.retry.safe && action !== 'retry';
  const next =
    outcome && (control || refused) ? (
      <div className="flex min-w-0 flex-col gap-1">
        {control}
        {refused && <RetryRefused outcome={outcome} />}
      </div>
    ) : undefined;

  return (
    <Card
      size="sm"
      role="region"
      aria-label={WORDS.title}
      className={start ? 'fleet-next' : undefined}
      data-testid="fleet-plugin-os-card"
      data-state={os?.state}>
      <CardContent className="flex flex-col gap-4">
        {blocked && <span className="text-sm">{WORDS.releaseBlocked}</span>}
        {unavailable && <Muted>{WORDS.unavailable}</Muted>}
        {unreported && (
          <div className="flex flex-wrap items-start justify-between gap-x-6 gap-y-4" data-testid="fleet-plugin-os-unreported">
            <h2 className="sr-only">{WORDS.title}</h2>
            <Muted>{WORDS.unreported}</Muted>
          </div>
        )}
        {os && (
          <div className="flex flex-wrap items-start justify-between gap-x-6 gap-y-4">
            <div className="fleet-slot-state flex min-w-0 flex-col gap-2" data-login={user && address ? os.state : undefined}>
              <h2 className="sr-only">{WORDS.title}</h2>
              {start ? (
                <>
                  <span className="text-base font-semibold">{WORDS.start}</span>
                  <Muted>{WORDS.startNote}</Muted>
                </>
              ) : (
                <Row>
                  <OsStatus os={os} prominent />
                  {os.state === 'Reinstalling' ? <Change from={os.current?.image} to={os.attempt?.image} /> : <Build image={os.image} />}
                  {active && <Muted>{elapsed(attempt?.createdAt, now)}</Muted>}
                  {os.state === 'Erasing' && <Muted>{elapsed(machine.deletingSince, now)}</Muted>}
                  {/* Only when the ending can't be shown below: the marker and the panel say the same. */}
                  {os.lastFailure && !outcome && <LastInstall result={os.lastFailure.result} />}
                </Row>
              )}
              {os.state === 'Installed' && os.current?.installedAt && (
                <Muted>
                  {WORDS.installed} <When at={os.current.installedAt} form="relative" now={now} />
                </Muted>
              )}
              {keyed && !user && <Muted>{WORDS.loginMissing}</Muted>}
              {keyed && user && !address && <Muted>{WORDS.loginNoAddress(user)}</Muted>}
            </div>
            {keyed && user && address && <LoginLines user={user} address={address} reinstalled={!!current?.replaces} />}
            {!failed && !outcome && control}
          </div>
        )}
        {os && active && <Attempt os={os} attempt={attempt} now={now} />}
        {os?.state === 'Erasing' && <Erase machine={machine} now={now} />}
        {lastFailed && outcome && <LastAttempt failed={lastFailed} image={os?.lastFailure?.image} outcome={outcome} next={failed ? undefined : next} now={now} />}
        {failed && <RefreshFailed what={WORDS.refreshWhat} onRetry={onRetry} />}
      </CardContent>
    </Card>
  );
}
