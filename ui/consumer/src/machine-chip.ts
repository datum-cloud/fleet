// The one status beside a machine's name. It is about the server; the OS
// status has its own place on the page.

import { installAction, isBound, type Install } from './installs';
import { osInstalling } from '../../shared/machine-status';
import { isExistingSystem, isSettling, machineHold, machineStatus, serverGone, type MachineDetail, type StatusTone } from './types';
import { MACHINE_PAGE_WORDS as PAGE, OS_STATE_WORDS } from '../../shared/wording';

export interface MachineChip {
  label: string;
  /** `running` is the only green one: the server was observed on. */
  tone: StatusTone | 'running' | 'next';
  moving: boolean;
  /** Why, when the label does not say it. */
  reason?: string;
}

/**
 * `installs` is absent while they are unknown, and `current` is false when
 * their latest read failed. Then no install is offered, so the chip does not
 * say that the machine is ready for one.
 *
 * The shared word for a bound machine is Ready, also when nothing can run on
 * it. Here such a machine is only Assigned: to the customer, with its power.
 * The list has a Power column, so with `inList` the chip leaves the power out.
 */
export function machineChip(machine: MachineDetail, installs: Install[] | undefined, current: boolean, inList = false): MachineChip {
  const { label, tone } = machineStatus(machine);
  const reason = machineHold(machine);
  const why = reason && reason.word !== label ? reason.word : reason?.tooltip;
  if (machine.deletingSince || !isBound(machine) || serverGone(machine)) {
    // Fleet lost the server, and the shared word for that is the one for a wait.
    const lost = machine.word === 'waiting' && serverGone(machine);
    if (lost) return { label: PAGE.server.none, tone: 'warning', moving: false, reason: why };
    return { label, tone, moving: isSettling(machine.word), reason: why };
  }
  if (osInstalling(machine.os)) return { label: OS_STATE_WORDS.Installing.customer, tone: 'muted', moving: true };
  if (machine.powerObserved === 'On' && machine.os?.state === 'Installed') return { label: PAGE.running, tone: 'running', moving: false };
  // Fleet prepares nothing on a server it took over as it was.
  if (machine.word === 'preparing' && !isExistingSystem(machine)) return { label, tone, moving: true, reason: why };
  if (installs && current && installAction(machine, installs) === 'install') return { label: PAGE.readyForSystem, tone: 'next', moving: false };
  return { label: PAGE.assigned[inList ? 'Unknown' : (machine.powerObserved ?? 'Unknown')], tone: 'ok', moving: false, reason: why };
}
