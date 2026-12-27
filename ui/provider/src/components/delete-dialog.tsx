import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { writeFailure } from '../lib/failure';
import { Button } from '@datum-cloud/datum-ui/button';
import { Form } from '@datum-cloud/datum-ui/form';
import { ConformAdapter } from '@datum-cloud/datum-ui/form/adapters/conform';
import { Icon } from '@datum-cloud/datum-ui/icons';
import { Trash2Icon } from 'lucide-react';
import type { ReactNode } from 'react';
import { z } from 'zod';
import './capacity.css';

/** A refused delete, when the record is no longer the one the list showed. */
export const CHANGED_SINCE_SEEN = 'This record changed since this list was read, so nothing was deleted. Close this and look at the record again before you delete it.';

function deleteFailure(error: Error, onlyAsSeen: boolean): string {
  const { conflict, reason } = writeFailure(error);
  return conflict && onlyAsSeen ? CHANGED_SINCE_SEEN : reason;
}

export function confirmSchema(name: string) {
  return z.object({
    confirm: z
      .string({ error: `Type ${name} to confirm.` })
      .refine((value) => value === name, `Type ${name} to confirm.`),
  });
}

/** The row button that opens a DeleteDialog. */
export function DeleteButton({ name, onClick }: { name: string; onClick: () => void }) {
  return (
    <Button
      type="quaternary"
      theme="borderless"
      size="small"
      htmlType="button"
      aria-label={`Delete ${name}`}
      onClick={onClick}>
      <Icon icon={Trash2Icon} className="size-4" />
    </Button>
  );
}

// Deleting is permanent and Fleet doesn't yet guard what still references the
// record, so the user types the name the page shows and the dialog says what
// breaks. When that name is a label, the resource name is shown once as well,
// since two records can share a label. Errors render in the dialog because
// staff-portal does not share its toast module.
export function DeleteDialog({
  name,
  label = name,
  typed = label,
  resource,
  warning,
  onlyAsSeen = false,
  pending,
  error,
  onConfirm,
  onOpenChange,
}: {
  /** The record to delete; the dialog is closed when absent. */
  name: string | undefined;
  /** The record as the page names it, when that is not its resource name. */
  label?: string;
  /** What the user types to confirm, when it is shorter than the label. */
  typed?: string;
  /** e.g. "machine capacity", used in the title. */
  resource: string;
  warning?: ReactNode;
  /** The delete applies only to the version the list showed, so a conflict means the record changed. */
  onlyAsSeen?: boolean;
  pending: boolean;
  error: Error | null;
  /** A returned promise that rejects keeps the dialog open with its error. */
  onConfirm: () => void | Promise<void>;
  onOpenChange: (open: boolean) => void;
}) {
  return (
    <ConformAdapter>
      <Form.Dialog
        // Cancel and Escape close it; the header X has no accessible name and would take first focus.
        showHeaderClose={false}
        // Remount per record so the typed name doesn't carry over.
        key={name}
        open={!!name}
        onOpenChange={onOpenChange}
        title={`Delete ${resource} ${label ?? ''}?`}
        description="This can't be undone."
        schema={confirmSchema(typed ?? '')}
        onSubmit={onConfirm}
        // A rejected onConfirm is already shown through `error`.
        onError={() => {}}
        loading={pending}
        submitType="danger"
        submitText="Delete"
        submitTextLoading="Deleting..."
        className="fleet-dialog w-full focus:ring-0 focus:outline-none sm:max-w-lg">
        <div className="space-y-4 px-5" data-testid="fleet-plugin-delete-form">
          {name && label !== name && <code className="block text-sm break-all" data-testid="fleet-plugin-delete-identifier">{name}</code>}
          {error && (
            <Alert variant="destructive">
              <AlertDescription>{deleteFailure(error, onlyAsSeen)}</AlertDescription>
            </Alert>
          )}
          {warning && <div className="text-muted-foreground text-sm" data-testid="fleet-plugin-delete-warning">{warning}</div>}
          <Form.Field name="confirm" label={`Type ${typed ?? ''} to confirm`} required>
            <Form.Input autoComplete="off" />
          </Form.Field>
        </div>
      </Form.Dialog>
    </ConformAdapter>
  );
}
