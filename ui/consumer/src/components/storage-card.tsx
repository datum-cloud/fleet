import { hasServer, type MachineDetail } from '../types';
import { DriveRow, useNow } from '../../../shared/ui';
import { STORAGE_WORDS } from '../../../shared/wording';
import { Card, CardContent } from '@datum-cloud/datum-ui/card';

/**
 * The server's drives in the order of the bays on the server card: size and
 * type, "Boot disk" on the one an install writes, and each drive's erase
 * during a release. No other label: what the OS does with a drive isn't seen.
 */
export function StorageCard({ machine }: { machine: MachineDetail }) {
  const now = useNow(10_000);
  const drives = hasServer(machine) ? machine.drives : [];
  return (
    <Card size="sm" className="min-w-0" role="region" aria-labelledby="fleet-storage-title" data-testid="fleet-plugin-storage">
      <CardContent className="flex flex-col gap-1">
        <h2 id="fleet-storage-title" className="text-base font-semibold">
          {STORAGE_WORDS.title}
        </h2>
        {drives.length ? (
          <ul className="fleet-rows m-0 list-none p-0">
            {drives.map((drive, index) => (
              <li key={drive.name || index}>
                <DriveRow drive={drive} now={now} lead={STORAGE_WORDS.bay(index + 1)} />
              </li>
            ))}
          </ul>
        ) : (
          <p className="text-muted-foreground py-2 text-sm">{STORAGE_WORDS.none}</p>
        )}
      </CardContent>
    </Card>
  );
}
