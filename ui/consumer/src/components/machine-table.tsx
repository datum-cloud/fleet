import { MachineStatus } from './machine-status';
import { usePluginBase } from './machines-page';
import { ReleaseButton } from './release-dialog';
import type { Install } from '../installs';
import { machineChip, type MachineChip } from '../machine-chip';
import { MACHINE_WORDS } from '../../../shared/wording';
import { machinePower, type MachineDetail } from '../types';
import { LastInstall, OsStatus, osStatusText, PowerReading, TipContent, useNow, When } from '../../../shared/ui';
import { DataTable, type DataTableFeatures, type FilterOption } from '@datum-cloud/datum-ui/data-table';
import { DateTime } from '@datum-cloud/datum-ui/date-time';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { Text } from '@datum-cloud/datum-ui/typography';
import type { ColumnDef } from '@tanstack/react-table';
import { useMemo } from 'react';
import { Link } from 'react-router';

/** A listed Machine with the status its own page shows, so both read the same. */
export type MachineRow = MachineDetail & { chip: MachineChip; status: string };

export function machineRows(machines: MachineDetail[], installs: Install[] | undefined, current: boolean): MachineRow[] {
  return machines.map((machine) => {
    const chip = machineChip(machine, installs, current, true);
    return { ...machine, chip, status: chip.label };
  });
}

type MachineColumn = ColumnDef<DataTableFeatures, MachineRow, unknown>;

function Muted({ children }: { children: React.ReactNode }) {
  return <Text textColor="muted">{children}</Text>;
}

function Mono({ children }: { children: React.ReactNode }) {
  return <span className="font-mono text-xs whitespace-nowrap">{children}</span>;
}

// Search matches what the row shows: the status label, not the phase behind it.
export function matchesSearch(machine: MachineRow, search: string): boolean {
  const needle = search.trim().toLowerCase();
  if (!needle) return true;
  return [
    machine.name,
    machine.status,
    machine.os ? osStatusText(machine.os) : '',
    machine.machineClass,
    machine.machineProfile,
    machine.location,
    ...machine.addresses,
  ]
    .join(' ')
    .toLowerCase()
    .includes(needle);
}

// A machine's page sits directly under the plugin's mount root.
function MachineLink({ name }: { name: string }) {
  const base = usePluginBase();
  return (
    <Link
      to={`${base}/${encodeURIComponent(name)}`}
      className="truncate font-medium hover:underline"
      title={name}>
      {name}
    </Link>
  );
}

// The first address, with the rest behind "+N".
function Addresses({ addresses }: { addresses: string[] }) {
  if (addresses.length === 0) return <Muted>—</Muted>;
  const [first, ...rest] = addresses;
  return (
    <span className="inline-flex items-center gap-1.5 whitespace-nowrap">
      <Mono>{first}</Mono>
      {rest.length > 0 && (
        <Tooltip message={<span className="font-mono text-xs">{rest.join(', ')}</span>}>
          <span className="text-muted-foreground cursor-default text-xs" aria-label={`and ${rest.join(', ')}`}>
            +{rest.length}
          </span>
        </Tooltip>
      )}
    </span>
  );
}

const nameColumn: MachineColumn = {
  id: 'name',
  accessorKey: 'name',
  header: 'Name',
  cell: ({ row }) => <MachineLink name={row.original.name} />,
};

const statusColumn: MachineColumn = {
  id: 'status',
  header: 'Status',
  cell: ({ row }) => <MachineStatus chip={row.original.chip} />,
};

// The profile name already says the cores and memory; the exact values pinned
// from it are in the tooltip.
const profileColumn: MachineColumn = {
  id: 'profile',
  header: 'Hardware profile',
  cell: ({ row }) => {
    const { machineProfile, cpu, memory } = row.original;
    const pinned = [cpu, memory].filter(Boolean).join(' · ');
    return (
      <Tooltip message={pinned} hidden={!pinned}>
        <span className="cursor-default">
          <Mono>{machineProfile}</Mono>
        </span>
      </Tooltip>
    );
  },
};

const addressColumn: MachineColumn = {
  id: 'address',
  header: 'Address',
  cell: ({ row }) => <Addresses addresses={row.original.addresses} />,
};

const locationColumn: MachineColumn = {
  id: 'location',
  header: 'Location',
  cell: ({ row }) => <Muted>{row.original.location}</Muted>,
};

function PowerCell({ machine }: { machine: MachineRow }) {
  const now = useNow();
  const power = machinePower(machine, now);
  return power ? <PowerReading power={power} now={now} variant="value" /> : <Muted>—</Muted>;
}

const powerColumn: MachineColumn = {
  id: 'power',
  header: 'Power',
  cell: ({ row }) => <PowerCell machine={row.original} />,
};

/** An installed image's tooltip: its build, or its label, then its name when that adds something. */
export function imageTip(image: { label: string; name: string; build?: string }): { title: string; name?: string } {
  const title = image.build ?? image.label;
  return { title, name: image.name !== title ? image.name : undefined };
}

// The OS status, the same words as on the Machine's page. A settled OS is
// plain text, cut short at the column's width; the image is in its tooltip,
// so a name that is cut is still readable there.
function OsCell({ machine }: { machine: MachineRow }) {
  const { os } = machine;
  if (!os) return <Muted>—</Muted>;
  const failure = os.lastFailure;
  const image = os.state === 'Installed' && os.image ? imageTip(os.image) : undefined;
  const tip = image && <TipContent title={image.title} time={image.name} />;
  return (
    <span className="inline-flex flex-wrap items-center gap-x-2 whitespace-nowrap">
      <span className={os.tone === 'settled' ? 'min-w-0 max-w-44' : undefined} data-testid="fleet-plugin-os-cell">
        <OsStatus os={os} tip={tip} truncate />
      </span>
      {failure && (
        <LastInstall
          result={failure.result}
          tip={<TipContent title={failure.image ? `${failure.image.label} · ${failure.resultLabel}` : failure.resultLabel} time={failure.endedAt && <When at={failure.endedAt} form="absolute" />} />}
        />
      )}
    </span>
  );
}

const osColumn: MachineColumn = {
  id: 'os',
  header: 'Operating system',
  cell: ({ row }) => <OsCell machine={row.original} />,
};

const createdColumn: MachineColumn = {
  id: 'created',
  header: 'Created',
  cell: ({ row }) =>
    row.original.createdAt ? (
      <DateTime
        date={row.original.createdAt}
        variant="relative"
        addSuffix
        className="text-muted-foreground text-sm whitespace-nowrap"
      />
    ) : (
      <Muted>—</Muted>
    ),
};

// Address shows only when some machine has one.
export function machineColumns(machines: MachineRow[]): MachineColumn[] {
  return [
    nameColumn,
    statusColumn,
    osColumn,
    profileColumn,
    locationColumn,
    ...(machines.some((m) => m.addresses.length > 0) ? [addressColumn] : []),
    powerColumn,
    createdColumn,
  ];
}

// ---- Filters: Status, Location and Class ----

const sortedOptions = (values: Iterable<string>): FilterOption[] =>
  [...new Set(values)].sort((a, b) => a.localeCompare(b)).map((v) => ({ label: v, value: v }));

/**
 * Status choices are the statuses the listed machines show, in the order of
 * the machine words behind them, then by name, so a poll never reorders them.
 * Two machines that read the same are one choice.
 */
export function statusOptions(machines: MachineRow[]): FilterOption[] {
  const order = Object.keys(MACHINE_WORDS);
  const rank = new Map<string, number>();
  for (const m of machines) rank.set(m.status, Math.min(rank.get(m.status) ?? Infinity, order.indexOf(m.word)));
  return [...rank.keys()]
    .sort((a, b) => (rank.get(a) as number) - (rank.get(b) as number) || a.localeCompare(b))
    .map((w) => ({ label: w, value: w }));
}

/** The Status filter compares the status the row shows. */
export const FILTER_FNS = {
  status: (cell: unknown, value: unknown) => value == null || value === '' || cell === value,
};

function Filters({ machines }: { machines: MachineRow[] }) {
  return (
    <>
      <DataTable.SelectFilter
        column="status"
        label="Status"
        placeholder="Status: All"
        className="w-auto"
        searchable={false}
        options={statusOptions(machines)}
      />
      <DataTable.SelectFilter
        column="location"
        label="Location"
        placeholder="Location: All"
        className="w-auto"
        searchable={false}
        options={sortedOptions(machines.map((m) => m.location))}
      />
      <DataTable.SelectFilter
        column="machineClass"
        label="Class"
        placeholder="Class: All"
        className="w-auto"
        searchable={false}
        options={sortedOptions(machines.map((m) => m.machineClass))}
      />
    </>
  );
}

export const MACHINE_PAGE_SIZE = 50;
const PAGE_SIZES = [MACHINE_PAGE_SIZE, 100];

// A machine already releasing has nothing left to release.
export function MachineTable({
  machines,
  onRelease,
}: {
  machines: MachineRow[];
  onRelease: (machine: MachineRow) => void;
}) {
  const withActions = useMemo<MachineColumn[]>(
    () => [
      ...machineColumns(machines),
      {
        id: 'actions',
        header: '',
        cell: ({ row }) =>
          row.original.phase === 'Releasing' ? null : (
            <div className="flex justify-end">
              <ReleaseButton name={row.original.name} onClick={() => onRelease(row.original)} />
            </div>
          ),
      },
    ],
    [machines, onRelease]
  );

  return (
    <DataTable.Client
      data={machines}
      columns={withActions}
      getRowId={(machine) => machine.name}
      pageSize={MACHINE_PAGE_SIZE}
      defaultSort={[{ id: 'name', desc: false }]}
      searchFn={matchesSearch}
      filterFns={FILTER_FNS}
      className="space-y-4">
      <div className="flex flex-wrap items-center gap-2" data-testid="fleet-plugin-machine-filters">
        <DataTable.Search placeholder="Search machines" className="w-full sm:max-w-xs" />
        <Filters machines={machines} />
      </div>
      <div className="overflow-x-auto rounded-lg border" data-testid="fleet-plugin-machine-table">
        <DataTable.Content
          emptyMessage={
            <Text as="p" textColor="muted" className="py-8 text-center">
              No machines match your search or filters.
            </Text>
          }
        />
      </div>
      {machines.length > MACHINE_PAGE_SIZE && <DataTable.Pagination pageSizes={PAGE_SIZES} />}
    </DataTable.Client>
  );
}
