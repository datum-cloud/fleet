// What is recorded of a machine, newest first. Fleet keeps no event log for a
// customer, so this reads the times on the Machine and its Installations. A
// condition's time is only its last change, and nothing says who asked.

import { at, belongsTo, imageLabel, isSecond, isTakenBack, type Install, type OsImage } from './installs';
import type { MachineDetail } from './types';
import { MACHINE_PAGE_WORDS } from '../../shared/wording';

export interface HistoryEvent {
  id: string;
  text: string;
  time: string;
}

const WORDS = MACHINE_PAGE_WORDS.history;

function failedText(install: Install, image: string): string {
  if (isTakenBack(install)) return install.touchedDisk ? WORDS.takenBackUnrecorded(image) : WORDS.takenBack(image);
  return isSecond(install) ? WORDS.notRun(image) : WORDS.failed(image);
}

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
    // Fleet records when it took the install on, and not when that began on the
    // server. One it took on can still end without having run.
    events.push({ id: `${id}-accepted`, text: WORDS.installAccepted(image), time: install.startedAt });
    if (install.phase === 'installed') events.push({ id: `${id}-ended`, text: WORDS.installed(image), time: install.endedAt });
    if (install.phase === 'failed') events.push({ id: `${id}-ended`, text: failedText(install, image), time: install.endedAt });
  }
  events.push({ id: 'released', text: WORDS.released, time: machine.deletingSince });
  return events
    .filter((event): event is HistoryEvent => at(event.time) > 0)
    .map((event, order) => ({ event, order }))
    .sort((a, b) => at(b.event.time) - at(a.event.time) || b.order - a.order)
    .map(({ event }) => event);
}
