import type { MachineChip } from '../machine-chip';
import { Badge } from '@datum-cloud/datum-ui/badge';
import { SpinnerIcon } from '@datum-cloud/datum-ui/icons';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';

export function Dot({ tone }: { tone: MachineChip['tone'] }) {
  return <span aria-hidden className="fleet-dot" data-tone={tone} />;
}

/** Dot and label, for table cells: the chip of the Machine's page, without its badge. The reason shows on hover. */
export function MachineStatus({ chip }: { chip: MachineChip }) {
  const { tone, label, moving, reason } = chip;
  return (
    <Tooltip message={reason} hidden={!reason}>
      <span
        className="inline-flex cursor-default items-center gap-2 text-sm whitespace-nowrap"
        data-testid="fleet-plugin-machine-status"
        aria-label={reason ? `${label}: ${reason}` : undefined}>
        {moving ? <SpinnerIcon size="xs" aria-hidden /> : <Dot tone={tone} />}
        {label}
      </span>
    </Tooltip>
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
