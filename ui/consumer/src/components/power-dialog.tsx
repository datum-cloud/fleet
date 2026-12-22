import { ConfirmDeleteDialog } from './confirm-delete-dialog';
import { INSTALL_WORDS, MACHINE_PAGE_WORDS, POWER_REQUEST_WORDS, POWER_WORDS } from '../../../shared/wording';
import type { PowerState } from '../../../shared/fleet-api';
import { ApiError, useRestartMachine, useSetMachinePower } from '../lib/api';
import { powerRequest, type Machine } from '../types';
import { Button } from '@datum-cloud/datum-ui/button';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuTrigger,
} from '@datum-cloud/datum-ui/dropdown';
import { Icon } from '@datum-cloud/datum-ui/icons';
import { toast } from '@datum-cloud/datum-ui/toast';
import { Text } from '@datum-cloud/datum-ui/typography';
import { ChevronDownIcon, PowerIcon, PowerOffIcon, RotateCwIcon } from 'lucide-react';
import { useId, type Ref, type RefObject } from 'react';
import { useParams } from 'react-router';

const MENUS = MACHINE_PAGE_WORDS.menus;

type PowerInput = Pick<Machine, 'powerIntent' | 'powerObserved' | 'powerFailed'>;

/**
 * The power a customer can ask for next: Off when the machine is on or was
 * asked to be, On otherwise. The latest request wins over the last report,
 * so a machine still turning on offers Off.
 */
export function nextPower(machine: PowerInput): PowerState {
  return (machine.powerIntent ?? machine.powerObserved) === 'On' ? 'Off' : 'On';
}

// What the new request does, then where the current one stands, if anywhere.
function description(state: PowerState, power: PowerInput | undefined): string {
  const key = power && powerRequest(power);
  return key ? `${DESCRIPTION[state]} ${POWER_REQUEST_WORDS[key].sentence}` : DESCRIPTION[state];
}

const DESCRIPTION: Record<PowerState, string> = {
  Off: "The server turns off without a guest shutdown, and stays off until you turn it on. Anything running on it stops.",
  On: 'The server turns on and stays on until you turn it off.',
};

/**
 * The header's Power menu: the one next power state, or both when Fleet
 * reports the last request failed, so the customer chooses the state to ask
 * for again; and Restart for a server that is on. All are off while an
 * operating system is installing, because each would stop the installer. The
 * menu then says so, because a disabled item gets no hover or focus.
 */
export function PowerMenu({
  machine,
  installing,
  buttonRef,
  onPower,
  onRestart,
}: {
  machine: PowerInput;
  installing?: boolean;
  /** Gets the menu's button, for the dialogs to return the focus to. */
  buttonRef?: Ref<HTMLButtonElement>;
  onPower: (state: PowerState) => void;
  onRestart: () => void;
}) {
  const noteId = useId();
  const states: PowerState[] = powerRequest(machine) === 'failed' ? ['On', 'Off'] : [nextPower(machine)];
  return (
    <DropdownMenu modal={false}>
      <DropdownMenuTrigger ref={buttonRef} asChild>
        <Button
          type="quaternary"
          theme="outline"
          size="small"
          htmlType="button"
          data-testid="fleet-plugin-power-menu"
          icon={<Icon icon={PowerIcon} size={14} />}>
          {MENUS.power}
          <Icon icon={ChevronDownIcon} size={14} aria-hidden />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" aria-describedby={installing ? noteId : undefined}>
        {installing && (
          <DropdownMenuLabel id={noteId} className="text-muted-foreground text-xs font-normal">
            {INSTALL_WORDS.powerOff}
          </DropdownMenuLabel>
        )}
        {states.map((state) => (
          <DropdownMenuItem
            key={state}
            disabled={installing}
            data-testid="fleet-plugin-power-button"
            onSelect={() => onPower(state)}>
            <Icon icon={state === 'Off' ? PowerOffIcon : PowerIcon} size={14} />
            {MENUS.turn[state]}
          </DropdownMenuItem>
        ))}
        {machine.powerObserved === 'On' && (
          <DropdownMenuItem disabled={installing} data-testid="fleet-plugin-restart-button" onSelect={onRestart}>
            <Icon icon={RotateCwIcon} size={14} />
            {MENUS.restart}
          </DropdownMenuItem>
        )}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

/** Where the power request stands, in one line for the machine's page. */
export function PowerRequestNote({ machine }: { machine: PowerInput }) {
  const key = powerRequest(machine);
  if (!key) return null;
  const { customer, sentence } = POWER_REQUEST_WORDS[key];
  return (
    <Text
      as="p"
      textColor="muted"
      className="text-xs"
      data-testid="fleet-plugin-power-request"
      data-state={key}>
      {customer}. {sentence}
    </Text>
  );
}

// Power sets spec.powerState after the user types the machine's name. The
// page then shows the requested state in amber until Fleet reports it.
// Errors go to a toast, without the API's text, and the dialog stays open.
export function PowerDialog({
  name,
  state,
  power,
  returnFocus,
  onOpenChange,
}: {
  /** The machine to power on or off; the dialog is closed when absent. */
  name: string | undefined;
  state: PowerState;
  /** The machine's requested and reported power, to say where a request stands. */
  power?: PowerInput;
  returnFocus?: RefObject<HTMLElement | null>;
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
      description={description(state, power)}
      confirmLabel={`Power ${word}`}
      confirmValue={name ?? ''}
      confirmType={state === 'Off' ? 'danger' : 'primary'}
      returnFocus={returnFocus}
      onConfirm={confirm}
    />
  );
}

// Restart asks for one restart after the user types the machine's name.
// Errors go to a toast, without the API's text, and the dialog stays open.
export function RestartDialog({
  name,
  returnFocus,
  onOpenChange,
}: {
  /** The machine to restart; the dialog is closed when absent. */
  name: string | undefined;
  returnFocus?: RefObject<HTMLElement | null>;
  onOpenChange: (open: boolean) => void;
}) {
  const { projectId } = useParams<{ projectId: string }>();
  const mutation = useRestartMachine(projectId);

  const confirm = async () => {
    if (!name) return;
    try {
      await mutation.mutateAsync(name);
      toast.success(`Requested a restart of ${name}`);
    } catch (error) {
      if (error instanceof ApiError && error.status === 403) {
        toast.error("You don't have permission to restart this machine.");
      } else {
        toast.error("Couldn't restart the machine.");
      }
      throw error;
    }
  };

  return (
    <ConfirmDeleteDialog
      open={!!name}
      onOpenChange={onOpenChange}
      title={`Restart ${name ?? ''}?`}
      description="The server restarts once. Anything running on it stops while it restarts."
      confirmLabel="Restart"
      confirmValue={name ?? ''}
      confirmType="danger"
      returnFocus={returnFocus}
      onConfirm={confirm}
    />
  );
}
