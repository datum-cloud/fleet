// What is recorded of a machine, newest first. This reads the times on the
// Machine and its Installations. A condition's time is only its last change,
// and nothing here says who asked.

import { at, belongsTo, imageLabel, type Install, type OsImage } from './installs';
import { readInstallationOutcome } from '../../shared/machine-status';
import type { MachineDetail } from './types';
import { MACHINE_PAGE_WORDS } from '../../shared/wording';

export interface HistoryEvent {
  id: string;
  text: string;
  time: string;
}

const WORDS = MACHINE_PAGE_WORDS.history;

export function machineHistory(machine: MachineDetail, installs: Install[] = [], images?: OsImage[]): HistoryEvent[] {
  // In the order they happen, which settles events of the same second.
  const events: { id: string; text: string; time?: string }[] = [{ id: 'created', text: WORDS.created, time: machine.createdAt }];
  for (const [type, text] of [['Accepted', WORDS.accepted], ['Bound', WORDS.assigned]] as const) {
    const condition = machine.conditions.find((c) => c.type === type);
    if (condition?.status === 'True') events.push({ id: type, text, time: condition.lastTransitionTime });
  }
  for (const install of installs.filter((i) => belongsTo(machine, i))) {
    const image = imageLabel(install.image, images);
    const id = install.uid ?? install.name;
    events.push({ id: `${id}-requested`, text: WORDS.requested(image), time: install.createdAt });
    const outcome = readInstallationOutcome(install.raw);
    if (outcome) events.push({ id: `${id}-ended`, text: WORDS.ended(image, outcome.label), time: install.raw.status?.completedAt });
  }
  events.push({ id: 'released', text: WORDS.released, time: machine.deletingSince });
  return events
    .filter((event): event is HistoryEvent => at(event.time) > 0)
    .map((event, order) => ({ event, order }))
    .sort((a, b) => at(b.event.time) - at(a.event.time) || b.order - a.order)
    .map(({ event }) => event);
}
