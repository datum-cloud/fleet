import { ConfirmDeleteDialog } from './confirm-delete-dialog';
import { INSTALL_WORDS, MACHINE_PAGE_WORDS, POWER_WORDS } from '../../../shared/wording';
import { PowerReading, useNow } from '../../../shared/ui';
import type { PowerState } from '../../../shared/fleet-api';
import { ApiError, useRestartMachine, useSetMachinePower } from '../lib/api';
import { machinePower, type Machine } from '../types';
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

type PowerInput = Pick<Machine, 'powerIntent' | 'powerObserved' | 'powerSource'>;

/**
 * The power a customer can ask for next: Off when the machine is on or was
 * asked to be, On otherwise. The latest request wins over the last report,
 * so a machine still turning on offers Off.
 */
export function nextPower(machine: PowerInput): PowerState {
  return (machine.powerIntent ?? machine.powerObserved) === 'On' ? 'Off' : 'On';
}

// What the new request does, then where the current one stands, in the API's words.
function description(state: PowerState, power: PowerInput | undefined): string {
  const message = power && machinePower(power, Date.now())?.request?.message;
  return message ? `${DESCRIPTION[state]} ${message}` : DESCRIPTION[state];
}

const DESCRIPTION: Record<PowerState, string> = {
  Off: "The server turns off without a guest shutdown, and stays off until you turn it on. Anything running on it stops.",
  On: 'The server turns on and stays on until you turn it off.',
};

/**
 * The header's Power menu: the one next power state, and Restart for a
 * server that is on. Restart is off while power is set to Off, which the
 * menu says: the server stays off, and Fleet ends a restart of a server that
 * is off as failed. All are off while an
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
  const refusedId = useId();
  const states: PowerState[] = [nextPower(machine)];
  // While the lasting setting is Off the server stays off, and a restart of it ends failed, so the menu says why there is none.
  const setOff = machine.powerIntent === 'Off';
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
      <DropdownMenuContent align="end" aria-describedby={installing ? noteId : setOff ? refusedId : undefined}>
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
        {(machine.powerObserved === 'On' || setOff) && (
          <DropdownMenuItem disabled={installing || setOff} data-testid="fleet-plugin-restart-button" onSelect={onRestart}>
            <Icon icon={RotateCwIcon} size={14} />
            {MENUS.restart}
          </DropdownMenuItem>
        )}
        {setOff && !installing && (
          <DropdownMenuLabel id={refusedId} className="text-muted-foreground text-xs font-normal">
            {MENUS.restartRefused}
          </DropdownMenuLabel>
        )}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

/**
 * Where the power setting stands while the server hasn't reached it:
 * Powering on or off, and the API's sentence once that is slow or held, so it
 * reads on touch too. A request that ended without effect, such as a failed
 * restart, shows only the API's sentence.
 */
export function PowerRequestNote({ machine }: { machine: PowerInput }) {
  const now = useNow();
  const power = machinePower(machine, now);
  const request = power?.request;
  const held = !!request && request.reason !== 'InProgress';
  if (!power || (!power.pending && !held)) return null;
  const said = power.pending?.slow || held ? request?.message : undefined;
  return (
    <Text
      as="p"
      textColor="muted"
      className="flex flex-wrap items-center gap-x-2 text-xs"
      data-testid="fleet-plugin-power-request"
      data-state={power.pending ? 'pending' : 'held'}
      data-slow={power.pending?.slow || undefined}>
      {power.pending && <PowerReading power={power} now={now} />}
      {said && <span>{said}</span>}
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
