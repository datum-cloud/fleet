import { ConfirmDeleteDialog } from './confirm-delete-dialog';
import { POWER_WORDS } from '../../../shared/wording';
import type { PowerState } from '../../../shared/fleet-api';
import { ApiError, useSetMachinePower } from '../lib/api';
import type { Machine } from '../types';
import { Button } from '@datum-cloud/datum-ui/button';
import { Icon } from '@datum-cloud/datum-ui/icons';
import { toast } from '@datum-cloud/datum-ui/toast';
import { PowerIcon, PowerOffIcon } from 'lucide-react';
import { useParams } from 'react-router';

type PowerInput = Pick<Machine, 'powerIntent' | 'powerObserved'>;

/**
 * The power a customer can ask for next: Off when the machine is on or was
 * asked to be, On otherwise. The latest request wins over the last report,
 * so a machine still turning on offers Off.
 */
export function nextPower(machine: PowerInput): PowerState {
  return (machine.powerIntent ?? machine.powerObserved) === 'On' ? 'Off' : 'On';
}

const DESCRIPTION: Record<PowerState, string> = {
  Off: "The server turns off without a guest shutdown, and stays off until you turn it on. Anything running on it stops.",
  On: 'The server turns on and stays on until you turn it off.',
};

// Fleet doesn't repeat a power request that failed for the same generation,
// so asking again means changing the request first.
function retryHint({ powerIntent, powerObserved }: PowerInput): string {
  if (powerIntent === undefined || powerObserved === undefined || powerIntent === powerObserved) return '';
  const asked = POWER_WORDS[powerIntent].customer.toLowerCase();
  const other = POWER_WORDS[powerObserved].customer.toLowerCase();
  return ` Power ${asked} was requested and isn't reported yet. Fleet doesn't repeat a request that failed, so to ask again, power the machine ${other} and then ${asked}.`;
}

/** The header button that opens a PowerDialog. */
export function PowerButton({ machine, onClick }: { machine: PowerInput; onClick: () => void }) {
  const next = nextPower(machine);
  return (
    <Button
      type="quaternary"
      theme="outline"
      size="xs"
      htmlType="button"
      data-testid="fleet-plugin-power-button"
      icon={<Icon icon={next === 'Off' ? PowerOffIcon : PowerIcon} size={12} />}
      onClick={onClick}>
      Power {POWER_WORDS[next].customer.toLowerCase()}
    </Button>
  );
}

// Power sets spec.powerState after the user types the machine's name. The
// page then shows the requested state in amber until Fleet reports it.
// Errors go to a toast, without the API's text, and the dialog stays open.
export function PowerDialog({
  name,
  state,
  power,
  onOpenChange,
}: {
  /** The machine to power on or off; the dialog is closed when absent. */
  name: string | undefined;
  state: PowerState;
  /** The machine's requested and reported power, for the retry hint. */
  power?: PowerInput;
  onOpenChange: (open: boolean) => void;
}) {
  const { projectId } = useParams<{ projectId: string }>();
  const mutation = useSetMachinePower(projectId);
  const word = POWER_WORDS[state].customer.toLowerCase();

  const confirm = async () => {
    if (!name) return;
    try {
      await mutation.mutateAsync({ name, state });
      toast.success(`Requested power ${word} for ${name}`);
    } catch (error) {
      if (error instanceof ApiError && error.status === 403) {
        toast.error("You don't have permission to change this machine's power.");
      } else {
        toast.error("Couldn't change the machine's power.");
      }
      throw error;
    }
  };

  return (
    <ConfirmDeleteDialog
      open={!!name}
      onOpenChange={onOpenChange}
      title={`Power ${word} ${name ?? ''}?`}
      description={DESCRIPTION[state] + (power ? retryHint(power) : '')}
      confirmLabel={`Power ${word}`}
      confirmValue={name ?? ''}
      confirmType={state === 'Off' ? 'danger' : 'primary'}
      onConfirm={confirm}
    />
  );
}
