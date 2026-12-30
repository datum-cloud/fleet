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
  type OsImage,
} from '../installs';
import { INSTALLS_OFFERED } from '../install-switch';
import { ApiError, useCancelInstall } from '../lib/api';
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
import { installCommand, retryName } from '../../../shared/metal-commands';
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
import { toast } from '@datum-cloud/datum-ui/toast';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { CheckIcon, DownloadIcon, RotateCcwIcon } from 'lucide-react';
import type { ReactNode } from 'react';
import { useParams } from 'react-router';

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

/**
 * The datumctl command for an action, as the page would ask for it: the
 * failed install's image for Try again and after a failure, the current one
 * for a reinstall. A retry of the same image needs its own name, or the
 * command finds the failed request again.
 */
export function actionCommand(action: Action, machine: MachineDetail, installs: Install[] | undefined, images: OsImage[] | undefined, project: string | undefined): { command: string; verb: 'install' | 'reinstall'; note?: string } {
  const os = machine.os;
  const failed = namedInstall(machine, installs, os?.lastFailure?.installation);
  const current = namedInstall(machine, installs, os?.current?.installation);
  const from = action === 'install' ? failed : (failed ?? current);
  const earlier = from?.image ?? (action === 'install' ? undefined : os?.image?.name);
  const listed = earlier ? images?.find((i) => i.name === earlier) : undefined;
  // An image the catalog no longer offers is not suggested again: the customer picks one.
  const image = listed && !listed.offered ? undefined : earlier;
  const offered = image ? listed : undefined;
  const keys = offered ? offered.takesKeys : from ? from.keys.length > 0 : true;
  const replaces = machine.currentInstallation;
  const again = !!failed && failed.image === image;
  // With no current installation the command line takes a first install
  // (predecessor None), even where an attempt may have written the disk.
  const verb = replaces ? 'reinstall' : 'install';
  const command = installCommand({
    verb,
    machine: machine.name,
    image,
    keys,
    replaces,
    name: again ? retryName(failed.name, (installs ?? []).map((i) => i.name)) : undefined,
    project,
  });
  return { command, verb, note: image ? undefined : WORDS.imagesHint };
}

/** One action: a button once installs are offered in the portal, else its command with Copy. */
function ActionControl({ action, machine, installs, images, onInstall }: {
  action: Action;
  machine: MachineDetail;
  installs?: Install[];
  images?: OsImage[];
  onInstall: (request: Omit<InstallRequest, 'id'>) => void;
}) {
  const { projectId } = useParams<{ projectId: string }>();
  if (!INSTALLS_OFFERED) {
    const { command, verb, note } = actionCommand(action, machine, installs, images, projectId);
    // The label names the command shown: a reinstall with nothing to replace is an install.
    const label = action === 'retry' ? WORDS.actions.retry : WORDS.actions[verb];
    return (
      <div className="fleet-slot-action flex min-w-0 flex-col" data-testid="fleet-plugin-os-action" data-action={action}>
        <CommandSnippet label={label} command={command} note={note} />
      </div>
    );
  }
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
      onClick={() => onInstall(requestFor(machine, installs))}>
      {WORDS.actions[action]}
    </Button>
  );
}

/** Try again where a retry isn't safe: shown, but off, with the API's reason. Touch reads the reason in the rows too. */
function RetryRefused({ outcome }: { outcome: OutcomeView }) {
  return (
    <Tooltip message={<TipContent title={OUTCOME_FACT_WORDS.retryRefused}>{outcome.retry?.reason}</TipContent>}>
      <span className="inline-flex" tabIndex={0} data-testid="fleet-plugin-retry-refused">
        <Button type="quaternary" theme="outline" size="small" htmlType="button" disabled icon={<Icon icon={RotateCcwIcon} size={14} />}>
          {WORDS.actions.retry}
        </Button>
      </span>
    </Tooltip>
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
  images,
  failed,
  onRetry,
  onInstall,
}: {
  machine: MachineDetail;
  /** Absent until read, and when the read was refused. */
  installs?: Install[];
  /** The project's images, to tell whether one takes SSH keys. */
  images?: OsImage[];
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
  // The server card says that there is no server, so the slot does not.
  if ((!os || !hasServer(machine)) && !blocked && !unavailable) return null;

  const active = os?.state === 'Waiting' || os?.state === 'Installing' || os?.state === 'Reinstalling';
  const attempt = active ? namedInstall(machine, installs, os?.attempt?.installation) : undefined;
  const current = os?.state === 'Installed' ? namedInstall(machine, installs, os.current?.installation) : undefined;
  const lastFailed = os && !active ? namedInstall(machine, installs, os.lastFailure?.installation) : undefined;
  const outcome = lastFailed && readInstallationOutcome(lastFailed.raw);
  const start = os?.state === 'NotInstalled' && action === 'install' && !outcome;
  const { user, address } = current?.login ?? {};
  // A login is only for an install that took SSH keys.
  const keyed = !!current && current.keys.length > 0;

  const control = action && <ActionControl action={action} machine={machine} installs={read} images={images} onInstall={onInstall} />;
  // After a failure the action goes in its Next row, beside a Try again that isn't safe.
  const next =
    outcome && (control || (outcome.retry && !outcome.retry.safe)) ? (
      <>
        {outcome.retry && !outcome.retry.safe && action !== 'retry' && <RetryRefused outcome={outcome} />}
        {control}
      </>
    ) : undefined;
  const cancel = os?.state === 'Waiting' && !machine.deletingSince && !failed && attempt && canCancel(attempt) ? <CancelButton install={attempt} /> : null;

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
            {cancel}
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
