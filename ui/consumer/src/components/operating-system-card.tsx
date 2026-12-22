import { RefreshFailed } from './states';
import {
  canCancel,
  canInstall,
  failureReason,
  imageLabel,
  isAllocationOnly,
  isExistingSystem,
  osView,
  predecessorOf,
  waitReason,
  type Install,
  type Login,
  type OsImage,
  type OsView,
} from '../installs';
import { ApiError, useCancelInstall } from '../lib/api';
import { useNow } from '../lib/use-now';
import { formatElapsed, type MachineDetail } from '../types';
import type { InstallRequest } from './install-dialog';
import { INSTALL_WORDS } from '../../../shared/wording';
import { Badge } from '@datum-cloud/datum-ui/badge';
import { Button } from '@datum-cloud/datum-ui/button';
import { Card, CardContent } from '@datum-cloud/datum-ui/card';
import { DateTime } from '@datum-cloud/datum-ui/date-time';
import { useCopyToClipboard } from '@datum-cloud/datum-ui/hooks';
import { Icon, SpinnerIcon } from '@datum-cloud/datum-ui/icons';
import { Skeleton } from '@datum-cloud/datum-ui/skeleton';
import { toast } from '@datum-cloud/datum-ui/toast';
import { CheckIcon, CopyIcon, HardDriveIcon } from 'lucide-react';
import type { ReactNode } from 'react';
import { useParams } from 'react-router';

const WORDS = INSTALL_WORDS;

function Muted({ children }: { children: ReactNode }) {
  return <span className="text-muted-foreground text-sm">{children}</span>;
}

function Row({ children }: { children: ReactNode }) {
  return <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1">{children}</div>;
}

function Command({ command }: { command: string }) {
  const [copied, copy] = useCopyToClipboard();
  return (
    <span className="flex min-w-0 items-center gap-1">
      <code className="font-mono text-xs break-all select-all">{command}</code>
      <Button
        type="quaternary"
        theme="borderless"
        size="xs"
        htmlType="button"
        aria-label={copied ? WORDS.copied : WORDS.copy(command)}
        icon={<Icon icon={copied ? CheckIcon : CopyIcon} size={12} />}
        onClick={() => void copy(command)}
      />
    </span>
  );
}

// `login` has passed toLogin, so both commands hold only a plain user name and
// an IP address.
function LoginLines({ login, reinstalled }: { login: Login; reinstalled: boolean }) {
  return (
    <div className="flex min-w-0 flex-col gap-1" data-testid="fleet-plugin-os-login">
      <Row>
        <Command command={`ssh ${login.user}@${login.address}`} />
        <span className="text-muted-foreground text-xs">{WORDS.addressNote}</span>
      </Row>
      {reinstalled && (
        <Row>
          <Command command={`ssh-keygen -R ${login.address}`} />
          <span className="text-muted-foreground text-xs">{WORDS.hostKeyNote}</span>
        </Row>
      )}
    </div>
  );
}

function Elapsed({ since }: { since?: string }) {
  const now = useNow();
  const ms = since ? Math.max(now - Date.parse(since), 0) : NaN;
  return Number.isFinite(ms) ? <Muted>{WORDS.soFar(formatElapsed(ms))}</Muted> : null;
}

function State({ view, machine, images }: { view: OsView; machine: MachineDetail; images?: OsImage[] }) {
  const { state } = view;
  switch (state.kind) {
    case 'none':
      return (
        <Muted>{isAllocationOnly(machine) ? WORDS.unavailable : isExistingSystem(machine) ? WORDS.existing : WORDS.none}</Muted>
      );
    case 'no-server':
      return <Muted>{WORDS.noServer}</Muted>;
    case 'disk-changed':
      return <span className="text-sm">{WORDS.diskChanged}</span>;
    case 'waiting':
      return (
        <Row>
          <SpinnerIcon size="xs" aria-hidden />
          <span className="text-sm font-medium">{WORDS.waiting}</span>
          <Muted>{waitReason(state.install)}</Muted>
          <Elapsed since={state.install.createdAt} />
        </Row>
      );
    case 'installing':
      return (
        <Row>
          <SpinnerIcon size="xs" aria-hidden />
          <span className="text-sm font-medium">{WORDS.installing(imageLabel(state.install.image, images))}</span>
          <Elapsed since={state.install.startedAt ?? state.install.createdAt} />
        </Row>
      );
    case 'installed': {
      const { install } = state;
      return (
        <>
          <Row>
            <span className="text-sm font-medium">{install ? imageLabel(install.image, images) : WORDS.installed}</span>
            {install?.endedAt && (
              <span className="text-muted-foreground text-sm">
                {WORDS.installed} <DateTime date={install.endedAt} variant="absolute" format="d MMM, HH:mm" />
              </span>
            )}
          </Row>
          {install?.login ? (
            <LoginLines login={install.login} reinstalled={!!install.replaces} />
          ) : (
            <Muted>{WORDS.loginMissing}</Muted>
          )}
        </>
      );
    }
    case 'failed':
      return (
        <>
          <Row>
            <Badge type="danger" theme="light">
              {state.reinstall ? WORDS.reinstallFailed : WORDS.failed}
            </Badge>
            <span className="min-w-0 text-sm">{failureReason(state.install)}</span>
          </Row>
          <span className="text-sm">
            {state.touched ? WORDS.diskChanged : WORDS.diskUnchanged}
            {state.reinstall && ` ${state.touched ? WORDS.previousGone : WORDS.previousKept}`}
          </span>
          {state.previous?.login && (
            <LoginLines login={state.previous.login} reinstalled={!!state.previous.replaces} />
          )}
        </>
      );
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
  const { state, settling } = view;
  if (machine.deletingSince || state.kind === 'installing') return null;
  if (state.kind === 'waiting') return canCancel(state.install) ? <CancelButton install={state.install} /> : null;
  if (settling || state.kind === 'no-server' || !canInstall(machine)) return null;
  const word = {
    none: WORDS.actions.install,
    'disk-changed': WORDS.actions.install,
    installed: WORDS.actions.reinstall,
    failed: WORDS.actions.retry,
  }[state.kind];
  const first = word === WORDS.actions.install;
  return (
    <Button
      type={first ? 'primary' : 'quaternary'}
      theme={first ? 'solid' : 'outline'}
      size="xs"
      htmlType="button"
      onClick={() => onInstall(requestFor(machine, view))}>
      {word}
    </Button>
  );
}

/**
 * The machine's operating system: what is installed, or where an install
 * stands. A failed read never shows as "Not installed", and no action is
 * offered on a state that may be out of date.
 */
export function OperatingSystemCard({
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
  return (
    <Card size="sm" data-testid="fleet-plugin-os-card" data-state={view?.state.kind}>
      <CardContent className="flex flex-col gap-3">
        <div className="flex flex-wrap items-center gap-2">
          <Icon icon={HardDriveIcon} size={14} className="text-muted-foreground" />
          <span className="text-sm font-semibold">{WORDS.title}</span>
          <span className="ml-auto">
            {view && !failed && <Action machine={machine} view={view} onInstall={onInstall} />}
          </span>
        </div>
        {view ? (
          <>
            <State view={view} machine={machine} images={images} />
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
