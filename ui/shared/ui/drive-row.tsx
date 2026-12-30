// One drive: size and type, "Boot disk", and its erase in place during a
// release. Staff extras (serial, model, BMC location) go in `children`, which
// opens under the row.

import type { DriveView } from '../machine-status';
import { DRIVE_WORDS } from '../wording';
import { When } from './when';
import { SpinnerIcon } from '@datum-cloud/datum-ui/icons';
import { CheckIcon, ChevronDownIcon, CircleIcon, XIcon } from 'lucide-react';
import type { ReactNode } from 'react';

function Erase({ erase, now }: { erase: NonNullable<DriveView['erase']>; now: number }) {
  const mark =
    erase.state === 'Erased' ? (
      <CheckIcon size={14} aria-hidden />
    ) : erase.state === 'Failed' ? (
      <XIcon size={14} aria-hidden />
    ) : erase.state === 'Erasing' ? (
      <SpinnerIcon size="xs" aria-hidden />
    ) : (
      <CircleIcon size={12} aria-hidden />
    );
  return (
    <span className="fleet-drive-erase" data-state={erase.state} data-testid="fleet-drive-erase">
      {mark}
      {erase.label}
      {erase.percent !== undefined && <span className="text-muted-foreground text-xs">{DRIVE_WORDS.percent(erase.percent)}</span>}
      {erase.erasedAt && (
        <span className="text-muted-foreground text-xs">
          <When at={erase.erasedAt} form="relative" now={now} />
        </span>
      )}
    </span>
  );
}

export function DriveRow({ drive, now, name, lead, children }: {
  drive: DriveView;
  now: number;
  /** Show the API's drive name (disk-0); staff only. */
  name?: boolean;
  /** Before the size, such as the bay ("Bay 1"). */
  lead?: ReactNode;
  /** Staff extras, opened under the row. */
  children?: ReactNode;
}) {
  const what = [drive.size ?? DRIVE_WORDS.sizeUnknown, drive.type].filter(Boolean).join(' ');
  return (
    <div className="fleet-drive" data-testid="fleet-drive" data-boot={drive.boot || undefined}>
      <span className="flex min-w-0 flex-wrap items-baseline gap-x-2">
        {lead && <span className="text-muted-foreground text-xs">{lead}</span>}
        <span>{what}</span>
        {name && <span className="text-muted-foreground font-mono text-xs">{drive.name}</span>}
      </span>
      {drive.erase ? <Erase erase={drive.erase} now={now} /> : drive.boot ? <span>{DRIVE_WORDS.boot}</span> : <span />}
      {children && (
        <details>
          {/* With the name in the row, the summary is a chevron alone. */}
          {name ? (
            <summary className="text-muted-foreground cursor-pointer list-none text-xs">
              <ChevronDownIcon size={14} aria-hidden />
              <span className="sr-only">{DRIVE_WORDS.details(drive.name)}</span>
            </summary>
          ) : (
            <summary className="text-muted-foreground cursor-pointer text-xs">{drive.name}</summary>
          )}
          {children}
        </details>
      )}
    </div>
  );
}
