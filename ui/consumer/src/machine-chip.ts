// The one status beside a machine's name.

import { hasSystem, installAction, isBound, type OsView } from './installs';
import { isExistingSystem, isSettling, machineHold, machineStatus, serverGone, type MachineDetail, type StatusTone } from './types';
import { INSTALL_WORDS, MACHINE_PAGE_WORDS as PAGE, REASON_WORDS } from '../../shared/wording';

export interface MachineChip {
  label: string;
  /** `running` is the only green one: the server was observed on. */
  tone: StatusTone | 'running' | 'next';
  moving: boolean;
  /** Why, when the label does not say it. */
  reason?: string;
}

/**
 * `view` is absent while the installs are unknown, and `current` is false when
 * their latest read failed. Then nothing is offered, so the chip does not say
 * that the machine is ready for an install.
 *
 * The shared word for a bound machine is Ready, also when nothing can run on
 * it. Here such a machine is only Assigned: to the customer, with its power.
 */
export function machineChip(machine: MachineDetail, view: OsView | undefined, current: boolean): MachineChip {
  const { label, tone } = machineStatus(machine);
  const reason = machineHold(machine);
  const why = reason && reason.word !== label ? reason.word : reason?.tooltip;
  if (machine.deletingSince || !isBound(machine) || serverGone(machine)) {
    // Fleet lost the server, and the shared word for that is the one for a wait.
    const lost = machine.word === 'waiting' && serverGone(machine);
    if (lost) return { label: PAGE.server.none, tone: 'warning', moving: false, reason: why };
    return { label, tone, moving: isSettling(machine.word), reason: why };
  }
  if (view?.state.kind === 'installing') {
    const label = view.state.install.startUnknown ? INSTALL_WORDS.admittedShort : (REASON_WORDS.Installing.customer ?? '');
    return { label, tone: 'muted', moving: true };
  }
  if (view && machine.powerObserved === 'On' && hasSystem(view)) return { label: PAGE.running, tone: 'running', moving: false };
  // Fleet prepares nothing on a server it took over as it was.
  if (machine.word === 'preparing' && !isExistingSystem(machine)) return { label, tone, moving: true, reason: why };
  if (view && current && installAction(machine, view) === 'install') return { label: PAGE.readyForSystem, tone: 'next', moving: false };
  return { label: PAGE.assigned[machine.powerObserved ?? 'Unknown'], tone: 'ok', moving: false, reason: why };
}
