import { RefreshFailed } from './states';
import {
  canCancel,
  failureReason,
  imageLabel,
  installAction,
  isAllocationOnly,
  isReleaseBlocked,
  isReleaseReported,
  osView,
  predecessorOf,
  saysNothingInstalled,
  waitReason,
  type Install,
  type Login,
  type OsImage,
  type OsState,
  type OsView,
} from '../installs';
import { INSTALLS_OFFERED } from '../install-switch';
import { ApiError, useCancelInstall } from '../lib/api';
import { useNow } from '../lib/use-now';
import { formatElapsed, hasServer, isExistingSystem, type MachineDetail } from '../types';
import type { InstallRequest } from './install-dialog';
import { dayFormat } from './machine-facts';
import { INSTALL_WORDS } from '../../../shared/wording';
import { Badge } from '@datum-cloud/datum-ui/badge';
import { Button } from '@datum-cloud/datum-ui/button';
import { Card, CardContent } from '@datum-cloud/datum-ui/card';
import { DateTime } from '@datum-cloud/datum-ui/date-time';
import { useCopyToClipboard } from '@datum-cloud/datum-ui/hooks';
import { Icon, SpinnerIcon } from '@datum-cloud/datum-ui/icons';
import { Skeleton } from '@datum-cloud/datum-ui/skeleton';
import { toast } from '@datum-cloud/datum-ui/toast';
import { CheckIcon, CopyIcon, DownloadIcon, RotateCcwIcon } from 'lucide-react';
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

function Command({ command, note }: { command: string; note: string }) {
  const [copied, copy] = useCopyToClipboard();
  return (
    <div className="flex min-w-0 flex-col gap-1">
      <span className="bg-background flex min-w-0 items-center justify-between gap-3 rounded-md px-3 py-2">
        <code className="min-w-0 font-mono text-xs wrap-anywhere sm:text-sm select-all">{command}</code>
        <Button
          type="quaternary"
          theme="outline"
          size="xs"
          htmlType="button"
          className="bg-card shrink-0"
          aria-label={copied ? WORDS.copied : WORDS.copy(command)}
          icon={<Icon icon={copied ? CheckIcon : CopyIcon} size={12} />}
          onClick={() => void copy(command)}>
          {copied ? WORDS.copied : WORDS.copyShort}
        </Button>
      </span>
      <span className="text-muted-foreground text-xs">{note}</span>
    </div>
  );
}

// Both come from a Login, which has passed toLogin, so the commands hold only a
// plain user name and an IP address.
function LoginLines({ user, address, reinstalled }: Required<Login> & { reinstalled: boolean }) {
  return (
    <div className="fleet-slot-login flex min-w-0 flex-col gap-3" data-testid="fleet-plugin-os-login">
      <Command command={`ssh ${user}@${address}`} note={WORDS.addressNote} />
      {reinstalled && <Command command={`ssh-keygen -R ${address}`} note={WORDS.hostKeyNote} />}
    </div>
  );
}

function Elapsed({ since }: { since?: string }) {
  const now = useNow();
  const ms = since ? Math.max(now - Date.parse(since), 0) : NaN;
  return Number.isFinite(ms) ? <Muted>{WORDS.soFar(formatElapsed(ms))}</Muted> : null;
}

// What happened to the disk. Some failures already say that nothing was
// installed, so the disk line then adds only what that leaves out.
function diskWords({ install, reinstall, touched }: Extract<OsState, { kind: 'failed' }>): string {
  const quiet = saysNothingInstalled(install);
  const disk = touched ? (quiet ? WORDS.diskChangedEarlier : WORDS.diskChanged) : quiet ? '' : WORDS.diskUnchanged;
  const previous = reinstall ? (touched ? WORDS.previousGone : WORDS.previousKept) : '';
  return [disk, previous].filter(Boolean).join(' ');
}

// What a slot without installs says. Only a server that Fleet installs on, and
// that ran nothing before, is "Not installed".
function noneWords(machine: MachineDetail): string {
  if (isReleaseBlocked(machine)) return WORDS.releaseBlocked;
  if (isReleaseReported(machine)) return WORDS.releasing;
  if (isExistingSystem(machine)) return WORDS.existing;
  if (!INSTALLS_OFFERED && !machine.deletingSince) return WORDS.off;
  return isAllocationOnly(machine) ? WORDS.unavailable : WORDS.none;
}

function State({ view, machine, images, offersInstall }: {
  view: OsView;
  machine: MachineDetail;
  images?: OsImage[];
  /** The slot has the button of a first install. */
  offersInstall: boolean;
}) {
  const { state } = view;
  switch (state.kind) {
    case 'none':
      if (offersInstall) {
        return (
          <>
            <Heading>{WORDS.start}</Heading>
            <Muted>{WORDS.startNote}</Muted>
          </>
        );
      }
      return (
        <>
          <Heading>{WORDS.title}</Heading>
          <Muted>{noneWords(machine)}</Muted>
        </>
      );
    case 'no-server':
      return (
        <>
          <Heading>{WORDS.title}</Heading>
          <Muted>{WORDS.noServer}</Muted>
        </>
      );
    case 'taken-back':
      return (
        <>
          <Heading>{WORDS.title}</Heading>
          <span className="text-sm">{failureReason(state.install)}</span>
          {state.install.touchedDisk && <span className="text-sm">{WORDS.diskChanged}</span>}
        </>
      );
    case 'disk-changed':
      return (
        <>
          <Heading>{WORDS.title}</Heading>
          <span className="text-sm">{WORDS.diskChanged}</span>
        </>
      );
    case 'waiting':
      return (
        <>
          <Row>
            <SpinnerIcon size="xs" aria-hidden />
            <Heading>{WORDS.waiting}</Heading>
            <Muted>{imageLabel(state.install.image, images)}</Muted>
          </Row>
          <Row>
            <Muted>{waitReason(state.install)}</Muted>
            <Elapsed since={state.install.createdAt} />
          </Row>
        </>
      );
    case 'installing':
      if (state.install.startUnknown) {
        return (
          <>
            <Row>
              <SpinnerIcon size="xs" aria-hidden />
              <Heading>{WORDS.admitted(imageLabel(state.install.image, images))}</Heading>
              <Elapsed since={state.install.startedAt ?? state.install.createdAt} />
            </Row>
            <Muted>{WORDS.admittedNote}</Muted>
          </>
        );
      }
      return (
        <Row>
          <SpinnerIcon size="xs" aria-hidden />
          <Heading>{WORDS.installing(imageLabel(state.install.image, images))}</Heading>
          <Elapsed since={state.install.startedAt ?? state.install.createdAt} />
        </Row>
      );
    case 'installed': {
      const { install } = state;
      return (
        <>
          <Heading>{install ? imageLabel(install.image, images) : WORDS.installed}</Heading>
          {install?.endedAt && (
            <span className="text-muted-foreground text-sm">
              {WORDS.installed}{' '}
              <DateTime date={install.endedAt} variant="absolute" format={`${dayFormat(install.endedAt, 'MMMM')}, HH:mm`} />
            </span>
          )}
          {!install?.login && <Muted>{WORDS.loginMissing}</Muted>}
        </>
      );
    }
    case 'failed': {
      const disk = diskWords(state);
      return (
        <>
          <Row>
            <Badge type="danger" theme="light" className="fleet-chip" data-tone="danger">
              {state.reinstall ? WORDS.reinstallFailed : WORDS.failed}
            </Badge>
            <span className="min-w-0 text-sm">{failureReason(state.install)}</span>
          </Row>
          {disk && <span className="text-sm">{disk}</span>}
        </>
      );
    }
  }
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
function requestFor(machine: MachineDetail, view: OsView): Omit<InstallRequest, 'id'> {
  const last = 'install' in view.state ? view.state.install : undefined;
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
  view,
  onInstall,
}: {
  machine: MachineDetail;
  view: OsView;
  onInstall: (request: Omit<InstallRequest, 'id'>) => void;
}) {
  const { state } = view;
  if (state.kind === 'waiting') {
    return !machine.deletingSince && canCancel(state.install) ? <CancelButton install={state.install} /> : null;
  }
  const action = installAction(machine, view);
  if (!action) return null;
  const first = action === 'install';
  return (
    <Button
      type={first ? 'primary' : 'quaternary'}
      theme={first ? 'solid' : 'outline'}
      size="small"
      htmlType="button"
      icon={<Icon icon={first ? DownloadIcon : RotateCcwIcon} size={14} />}
      onClick={() => onInstall(requestFor(machine, view))}>
      {WORDS.actions[action]}
    </Button>
  );
}

/**
 * The machine's operating system: what is installed, or where an install
 * stands. A failed read never shows as "Not installed", and no action is
 * offered on a state that may be out of date.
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
  images?: OsImage[];
  /** The latest read of the installs failed. */
  failed: boolean;
  onRetry: () => void;
  onInstall: (request: Omit<InstallRequest, 'id'>) => void;
}) {
  const view = installs && osView(machine, installs);
  const offersInstall = !!view && !failed && installAction(machine, view) === 'install';
  const ran = view?.state.kind === 'installed' ? view.state.install : view?.state.kind === 'failed' ? view.state.previous : undefined;
  const { user, address } = ran?.login ?? {};
  // The server card says that there is no server, so the slot does not.
  const noServer = !hasServer(machine) && (!view || view.state.kind === 'no-server');
  const blocked = isReleaseBlocked(machine);
  if (noServer && !failed && !blocked) return null;
  return (
    <Card
      size="sm"
      role="region"
      aria-label={WORDS.title}
      className={offersInstall ? 'fleet-next' : undefined}
      data-testid="fleet-plugin-os-card"
      data-state={view?.state.kind}>
      <CardContent className="flex flex-col gap-3">
        {/* A slot without an install says it in its own words. */}
        {blocked && (noServer || view?.state.kind !== 'none') && <span className="text-sm">{WORDS.releaseBlocked}</span>}
        {view ? (
          <>
            {!noServer && <div className="flex flex-wrap items-center justify-between gap-x-6 gap-y-4">
              <div className="fleet-slot-state flex min-w-0 flex-col gap-1" data-login={address ? view.state.kind : undefined}>
                <State view={view} machine={machine} images={images} offersInstall={offersInstall} />
                {user && !address && <Muted>{WORDS.loginNoAddress(user)}</Muted>}
              </div>
              {user && address && <LoginLines user={user} address={address} reinstalled={!!ran?.replaces} />}
              {!failed && <Action machine={machine} view={view} onInstall={onInstall} />}
            </div>}
            {view.second && (
              <span className="text-muted-foreground text-xs" data-testid="fleet-plugin-os-second">
                {view.second === 'waiting' ? WORDS.secondWaiting : WORDS.secondRefused}
              </span>
            )}
            {failed && <RefreshFailed what={WORDS.refreshWhat} onRetry={onRetry} />}
          </>
        ) : failed ? (
          <Row>
            <span className="text-sm">{WORDS.loadFailed}</span>
            <Button type="secondary" theme="outline" size="xs" htmlType="button" onClick={onRetry}>
              {WORDS.retry}
            </Button>
          </Row>
        ) : (
          <Skeleton className="h-4 w-44 rounded" aria-label={WORDS.loading} />
        )}
      </CardContent>
    </Card>
  );
}
