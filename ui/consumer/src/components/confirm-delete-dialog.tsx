import { Button } from '@datum-cloud/datum-ui/button';
import { Dialog } from '@datum-cloud/datum-ui/dialog';
import { Input } from '@datum-cloud/datum-ui/input';
import { Label } from '@datum-cloud/datum-ui/label';
import { useEffect, useId, useRef, useState, type RefObject } from 'react';

/**
 * Inside the dialog's content. Radix returns focus only to a Dialog.Trigger,
 * and datum-ui's Dialog.Content passes no onCloseAutoFocus, so a dialog opened
 * from a menu would leave the focus on the page. Runs once the content is gone.
 */
function ReturnFocus({ to }: { to: RefObject<HTMLElement | null> }) {
  const timer = useRef<ReturnType<typeof setTimeout>>(undefined);
  useEffect(() => {
    clearTimeout(timer.current);
    return () => {
      timer.current = setTimeout(() => {
        // Not when the user has already moved on.
        if (!document.activeElement || document.activeElement === document.body) to.current?.focus();
      });
    };
  }, [to]);
  return null;
}

export function ConfirmDeleteDialog({
  trigger,
  open: controlledOpen,
  onOpenChange,
  title,
  description,
  confirmLabel = 'Delete',
  confirmValue = 'DELETE',
  confirmType = 'danger',
  returnFocus,
  onConfirm,
}: {
  trigger?: React.ReactNode;
  open?: boolean;
  onOpenChange?: (open: boolean) => void;
  title: React.ReactNode;
  description: React.ReactNode;
  confirmLabel?: string;
  /** What the user must type to enable the confirm button. */
  confirmValue?: string;
  /** The confirm button's colour: danger for destructive actions, primary otherwise. */
  confirmType?: 'danger' | 'primary';
  /** What gets the focus once the dialog has closed, when no `trigger` opened it. */
  returnFocus?: RefObject<HTMLElement | null>;
  onConfirm: () => Promise<void>;
}) {
  const [uncontrolledOpen, setUncontrolledOpen] = useState(false);
  const [confirmText, setConfirmText] = useState('');
  const [isPending, setIsPending] = useState(false);
  const inputId = useId();

  const open = controlledOpen ?? uncontrolledOpen;
  // Also when the page closes it, so it never opens again already confirmed.
  if (!open && confirmText) setConfirmText('');
  const canSubmit = confirmText === confirmValue && !isPending;

  const setOpen = (next: boolean) => {
    setUncontrolledOpen(next);
    onOpenChange?.(next);
  };

  const submit = async () => {
    if (!canSubmit) return;
    setIsPending(true);
    try {
      await onConfirm();
      setOpen(false);
    } catch {
      return;
    } finally {
      setIsPending(false);
    }
  };

  return (
    <Dialog open={open} onOpenChange={(next) => !isPending && setOpen(next)}>
      {trigger && <Dialog.Trigger asChild>{trigger}</Dialog.Trigger>}
      <Dialog.Content>
        {returnFocus && <ReturnFocus to={returnFocus} />}
        <Dialog.Header
          title={title}
          description={description}
          descriptionClassName="break-words"
          onClose={isPending ? undefined : () => setOpen(false)}
        />
        <Dialog.Body className="px-5 py-0">
          <div className="mb-1 flex flex-col gap-3">
            <Label htmlFor={inputId} className="cursor-text select-text">
              Type "{confirmValue}" to confirm.
            </Label>
            <Input
              id={inputId}
              type="text"
              autoComplete="off"
              placeholder={confirmValue}
              value={confirmText}
              onChange={(e) => setConfirmText(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === 'Enter') void submit();
              }}
            />
          </div>
        </Dialog.Body>
        <Dialog.Footer>
          <Button
            type="quaternary"
            theme="borderless"
            htmlType="button"
            onClick={() => setOpen(false)}
            disabled={isPending}>
            Cancel
          </Button>
          <Button
            type={confirmType}
            theme="solid"
            htmlType="button"
            disabled={!canSubmit}
            loading={isPending}
            onClick={() => void submit()}>
            {confirmLabel}
          </Button>
        </Dialog.Footer>
      </Dialog.Content>
    </Dialog>
  );
}
