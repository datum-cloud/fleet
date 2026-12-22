// The one status beside a machine's name.

import { hasSystem, installAction, isBound, type OsView } from './installs';
import { isSettling, machineHold, machineStatus, serverGone, type MachineDetail, type StatusTone } from './types';
import { MACHINE_PAGE_WORDS, REASON_WORDS } from '../../shared/wording';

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
 */
export function machineChip(machine: MachineDetail, view: OsView | undefined, current: boolean): MachineChip {
  if (!machine.deletingSince && isBound(machine) && view) {
    if (view.state.kind === 'installing') return { label: REASON_WORDS.Installing.customer ?? '', tone: 'muted', moving: true };
    if (machine.powerObserved === 'On' && hasSystem(view)) return { label: MACHINE_PAGE_WORDS.running, tone: 'running', moving: false };
    if (current && machine.word !== 'preparing' && installAction(machine, view) === 'install') {
      return { label: MACHINE_PAGE_WORDS.readyForSystem, tone: 'next', moving: false };
    }
  }
  // Fleet lost the server, and the shared word for that is the one for a wait.
  if (machine.word === 'waiting' && serverGone(machine)) {
    return { label: MACHINE_PAGE_WORDS.server.none, tone: 'warning', moving: false, reason: MACHINE_PAGE_WORDS.hold.custodyLost };
  }
  const { label, tone } = machineStatus(machine);
  const hold = machineHold(machine);
  const reason = hold && hold.word !== label ? hold.word : hold?.tooltip;
  return { label, tone, moving: isSettling(machine.word), reason };
}
