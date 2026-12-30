import { MachineStatus } from './machine-status';
import { usePluginBase } from './machines-page';
import { ReleaseButton } from './release-dialog';
import { MACHINE_WORDS, type MachineWordKey } from '../../../shared/wording';
import { machinePower, machineStatus, type Machine } from '../types';
import { LastInstall, OsStatus, osStatusText, PowerReading, TipContent, useNow, When } from '../../../shared/ui';
import { DataTable, type DataTableFeatures, type FilterOption } from '@datum-cloud/datum-ui/data-table';
import { DateTime } from '@datum-cloud/datum-ui/date-time';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { Text } from '@datum-cloud/datum-ui/typography';
import type { ColumnDef } from '@tanstack/react-table';
import { useMemo } from 'react';
import { Link } from 'react-router';

type MachineColumn = ColumnDef<DataTableFeatures, Machine, unknown>;

function Muted({ children }: { children: React.ReactNode }) {
  return <Text textColor="muted">{children}</Text>;
}

function Mono({ children }: { children: React.ReactNode }) {
  return <span className="font-mono text-xs whitespace-nowrap">{children}</span>;
}

// Search matches what the row shows: the status label, not the phase behind it.
export function matchesSearch(machine: Machine, search: string): boolean {
  const needle = search.trim().toLowerCase();
  if (!needle) return true;
  return [
    machine.name,
    machineStatus(machine).label,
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
  cell: ({ row }) => <MachineStatus machine={row.original} />,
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

function PowerCell({ machine }: { machine: Machine }) {
  const now = useNow();
  const power = machinePower(machine, now);
  return power ? <PowerReading power={power} now={now} variant="value" /> : <Muted>—</Muted>;
}

const powerColumn: MachineColumn = {
  id: 'power',
  header: 'Power',
  cell: ({ row }) => <PowerCell machine={row.original} />,
};

// The OS status, the same words as on the Machine's page. A settled OS is
// plain text; the exact image is in its tooltip.
function OsCell({ machine }: { machine: Machine }) {
  const { os } = machine;
  if (!os) return <Muted>—</Muted>;
  const failure = os.lastFailure;
  const image = os.state === 'Installed' && os.image && (os.image.build || os.image.label !== os.image.name) ? os.image : undefined;
  return (
    <span className="inline-flex flex-wrap items-center gap-x-2 whitespace-nowrap">
      <OsStatus os={os} tip={image && <TipContent title={image.build ?? image.label} time={image.name} />} />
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
export function machineColumns(machines: Machine[]): MachineColumn[] {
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
 * Status choices are the customer words the listed machines show, in the
 * wording table's order. Two machine words that read the same to a customer
 * (Ready and an allocation-only Ready) are one choice.
 */
export function statusOptions(machines: Machine[]): FilterOption[] {
  const shown = new Set(machines.map((m) => MACHINE_WORDS[m.word].customer));
  const words = [...new Set(Object.values(MACHINE_WORDS).map((w) => w.customer))];
  return words.filter((w) => shown.has(w)).map((w) => ({ label: w, value: w }));
}

/** The Status filter compares the customer word, not the machine word behind it. */
export const FILTER_FNS = {
  word: (cell: unknown, value: unknown) =>
    value == null || value === '' || MACHINE_WORDS[cell as MachineWordKey]?.customer === value,
};

function Filters({ machines }: { machines: Machine[] }) {
  return (
    <>
      <DataTable.SelectFilter
        column="word"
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
  machines: Machine[];
  onRelease: (machine: Machine) => void;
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
      <div className="overflow-hidden rounded-lg border" data-testid="fleet-plugin-machine-table">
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
