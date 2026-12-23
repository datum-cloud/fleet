import { ConfirmDeleteDialog } from './confirm-delete-dialog';
import { ApiError, useReleaseMachine } from '../lib/api';
import { INSTALL_WORDS } from '../../../shared/wording';
import { Button } from '@datum-cloud/datum-ui/button';
import { Icon } from '@datum-cloud/datum-ui/icons';
import { toast } from '@datum-cloud/datum-ui/toast';
import { Trash2Icon } from 'lucide-react';
import type { RefObject } from 'react';
import { useParams } from 'react-router';

/** The one icon Release uses, in the list row and on the machine's page. */
export const RELEASE_ICON = Trash2Icon;

/** The row button that opens a ReleaseDialog. */
export function ReleaseButton({ name, onClick }: { name: string; onClick: () => void }) {
  return (
    <Button
      type="quaternary"
      theme="borderless"
      size="small"
      htmlType="button"
      aria-label={`Release ${name}`}
      onClick={onClick}>
      <Icon icon={RELEASE_ICON} className="size-4" />
    </Button>
  );
}

// Releasing deletes the machine after the user types its name. The machine stays,
// listed as Releasing, until Fleet finishes. Errors go to a toast, without the
// API's text, and the dialog stays open to retry.
//
// Releasing during an install is safe: the install runs to its end, then Fleet
// wipes the server and frees it. The dialog says the release takes that long.
export function ReleaseDialog({
  name,
  installRunning = false,
  returnFocus,
  onOpenChange,
}: {
  /** The machine to release; the dialog is closed when absent. */
  name: string | undefined;
  /** A server job is installing on it, or about to. */
  installRunning?: boolean;
  /** The menu button that led here. */
  returnFocus?: RefObject<HTMLElement | null>;
  onOpenChange: (open: boolean) => void;
}) {
  const { projectId } = useParams<{ projectId: string }>();
  const mutation = useReleaseMachine(projectId);

  const release = async () => {
    if (!name) return;
    try {
      await mutation.mutateAsync(name);
      toast.success(`Releasing machine ${name}`);
    } catch (error) {
      if (error instanceof ApiError && error.status === 403) {
        toast.error("You don't have permission to release machines in this project.");
      } else {
        toast.error("Couldn't release the machine.");
      }
      throw error;
    }
  };

  return (
    <ConfirmDeleteDialog
      open={!!name}
      onOpenChange={onOpenChange}
      title={`Release ${name ?? ''}?`}
      description={`You lose the server and the data on it. This can't be undone.${installRunning ? ` ${INSTALL_WORDS.releaseNote}` : ''}`}
      confirmLabel="Release"
      confirmValue={name ?? ''}
      returnFocus={returnFocus}
      onConfirm={release}
    />
  );
}
