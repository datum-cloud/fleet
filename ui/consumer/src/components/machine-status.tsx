import { POWER_WORDS } from '../../../shared/wording';
import type { MachineChip } from '../machine-chip';
import { isSettling, machineStatus, reasonText, type Machine, type StatusTone } from '../types';
import { Badge } from '@datum-cloud/datum-ui/badge';
import { SpinnerIcon } from '@datum-cloud/datum-ui/icons';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';

type StatusInput = Pick<Machine, 'word' | 'phaseReason'>;
type PowerInput = Pick<Machine, 'powerIntent' | 'powerObserved'>;

export function Dot({ tone }: { tone: MachineChip['tone'] }) {
  return <span aria-hidden className="fleet-dot" data-tone={tone} />;
}

// A status still moving (pending, waiting, preparing, releasing) spins
// instead of showing a dot.
function Mark({ machine, tone }: { machine: StatusInput; tone: StatusTone }) {
  const moving = isSettling(machine.word);
  return moving ? <SpinnerIcon size="xs" aria-hidden /> : <Dot tone={tone} />;
}

// The reason's customer word, unless the label already says it. An unmapped
// reason shows as its raw token; a message never shows.
function statusReason(machine: StatusInput, label: string): string | undefined {
  if (!machine.phaseReason) return undefined;
  const { word, tooltip } = reasonText(machine.phaseReason, label);
  return word !== label ? word : tooltip;
}

/** Dot and label, for table cells. The reason shows on hover. */
export function MachineStatus({ machine }: { machine: StatusInput }) {
  const { tone, label } = machineStatus(machine);
  const reason = statusReason(machine, label);
  return (
    <Tooltip message={reason} hidden={!reason}>
      <span
        className="inline-flex cursor-default items-center gap-2 text-sm whitespace-nowrap"
        data-testid="fleet-plugin-machine-status"
        aria-label={reason ? `${label}: ${reason}` : undefined}>
        <Mark machine={machine} tone={tone} />
        {label}
      </span>
    </Tooltip>
  );
}

/**
 * Observed power, then the requested state in amber when it differs. Intent
 * alone never says the machine is on, and an unmanaged machine has none.
 */
export function Power({ machine, lower }: { machine: PowerInput; lower?: boolean }) {
  const { powerObserved, powerIntent } = machine;
  if (!powerObserved) return <>—</>;
  const say = (s: keyof typeof POWER_WORDS) => (lower ? POWER_WORDS[s].customer.toLowerCase() : POWER_WORDS[s].customer);
  const differs = powerIntent !== undefined && powerIntent !== powerObserved;
  return (
    <span
      data-testid="fleet-plugin-power"
      aria-label={differs ? `${say(powerObserved)}, requested ${say(powerIntent)}` : undefined}>
      {say(powerObserved)}
      {differs && <span className="fleet-warn"> → {say(powerIntent)}</span>}
    </span>
  );
}

const CHIP_TYPE: Record<MachineChip['tone'], 'success' | 'primary' | 'muted' | 'warning' | 'danger'> = {
  running: 'success',
  next: 'primary',
  ok: 'muted',
  muted: 'muted',
  warning: 'warning',
  danger: 'danger',
};

/** The one status beside a machine's title. The reason shows on hover and is read out. */
export function MachineStatusChip({ chip }: { chip: MachineChip }) {
  const { label, tone, moving, reason } = chip;
  return (
    <Tooltip message={reason} hidden={!reason}>
      <Badge
        type={CHIP_TYPE[tone]}
        theme="light"
        className="fleet-chip shrink-0 cursor-default gap-1.5 rounded-full whitespace-nowrap"
        data-tone={tone}
        data-testid="fleet-plugin-machine-status"
        aria-label={reason ? `${label}: ${reason}` : undefined}>
        {moving ? <SpinnerIcon size="xs" aria-hidden /> : <Dot tone={tone} />}
        {label}
      </Badge>
    </Tooltip>
  );
}
