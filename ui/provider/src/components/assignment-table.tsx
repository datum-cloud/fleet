import { Button } from '@datum-cloud/datum-ui/button';
import { ScrollFrame } from './scroll-fade';
import { DeleteButton } from './delete-dialog';
import { SEARCH_MIN_ROWS } from './fleet-page';
import { StatusBadge } from './status-badge';
import { StatePopover } from './state-popover';
import './capacity.css';
import { assignmentStatus, audienceLabel, profileRestrictionLabel, type AssignmentStatus } from '../lib/offerings';
import type { OfferingAssignment } from '../types';
import { DataTable, type DataTableFeatures } from '@datum-cloud/datum-ui/data-table';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { Text } from '@datum-cloud/datum-ui/typography';
import type { ColumnDef } from '@tanstack/react-table';
import { useMemo } from 'react';

/** An assignment as the table shows it. Labels are for reading; writes use the resource names. */
export interface AssignmentRow extends OfferingAssignment {
  offeringLabel: string;
  audienceText: string;
  profilesText: string;
  status: AssignmentStatus;
  /** The row's name in action labels: "offering · audience". */
  shown: string;
}

export function assignmentRows(
  assignments: OfferingAssignment[],
  offeringLabel: (name: string) => string,
  projectLabel: (name: string) => string
): AssignmentRow[] {
  return assignments.map((a) => {
    const audienceText = audienceLabel(a.audience, projectLabel);
    return {
      ...a,
      offeringLabel: offeringLabel(a.offering),
      audienceText,
      profilesText: profileRestrictionLabel(a.profiles),
      status: assignmentStatus(a),
      shown: `${offeringLabel(a.offering)} · ${audienceText}`,
    };
  });
}

type AssignmentColumn = ColumnDef<DataTableFeatures, AssignmentRow, unknown>;

function Muted({ children }: { children: React.ReactNode }) {
  return <Text textColor="muted">{children}</Text>;
}

// A named project reads "organization / project"; its resource name is the tooltip.
function AudienceCell({ row }: { row: AssignmentRow }) {
  const project = row.audience.kind === 'project' ? row.audience.project : undefined;
  return (
    <Tooltip message={project} hidden={!project || project === row.audienceText}>
      <span>{row.audienceText}</span>
    </Tooltip>
  );
}

/** An assignment's status: the badge opens the reason and the deciding condition as Fleet wrote it. */
export function AssignmentStatusBadge({ status, testId = 'fleet-plugin-assignment-status' }: { status: AssignmentStatus; testId?: string }) {
  return (
    <StatePopover
      label={status.label}
      badge={status.type}
      reason={status.reason ?? status.label}
      detail={status.raw?.split('\n')}
      testId={testId}
      data={{ unsupported: status.unsupported?.join(',') }}
    />
  );
}

function matchesSearch(row: AssignmentRow, search: string): boolean {
  const needle = search.trim().toLowerCase();
  if (!needle) return true;
  return [row.offeringLabel, row.offering, row.audienceText, row.audience.kind === 'project' && row.audience.project, row.profilesText, row.state, row.status.label]
    .filter(Boolean)
    .join(' ')
    .toLowerCase()
    .includes(needle);
}

const columns: AssignmentColumn[] = [
  { id: 'offering', accessorKey: 'offeringLabel', header: 'Offering', cell: ({ row }) => <Text weight="medium">{row.original.offeringLabel}</Text> },
  { id: 'audience', accessorKey: 'audienceText', header: 'Project', cell: ({ row }) => <AudienceCell row={row.original} /> },
  { id: 'profiles', header: 'Hardware profiles', cell: ({ row }) => <Muted>{row.original.profilesText}</Muted> },
  {
    id: 'state',
    accessorKey: 'state',
    header: 'State',
    cell: ({ row }) => <StatusBadge type={row.original.state === 'Active' ? 'success' : 'muted'}>{row.original.state}</StatusBadge>,
  },
  { id: 'status', header: 'Status', cell: ({ row }) => <AssignmentStatusBadge status={row.original.status} /> },
];

export function AssignmentTable({
  rows,
  onProfiles,
  onState,
  onDelete,
}: {
  rows: AssignmentRow[];
  onProfiles: (row: AssignmentRow) => void;
  onState: (row: AssignmentRow) => void;
  onDelete: (row: AssignmentRow) => void;
}) {
  const withActions = useMemo<AssignmentColumn[]>(
    () => [
      ...columns,
      {
        id: 'actions',
        header: '',
        cell: ({ row }) => {
          const verb = row.original.state === 'Suspended' ? 'Resume' : 'Suspend';
          return (
            <div className="flex items-center justify-end gap-3">
              <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link" aria-label={`Change hardware profiles for ${row.original.shown}`} onClick={() => onProfiles(row.original)}>
                Hardware profiles
              </Button>
              <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link" aria-label={`${verb} ${row.original.shown}`} onClick={() => onState(row.original)}>
                {verb}
              </Button>
              <DeleteButton name={row.original.shown} onClick={() => onDelete(row.original)} />
            </div>
          );
        },
      },
    ],
    [onProfiles, onState, onDelete]
  );

  return (
    <DataTable.Client data={rows} columns={withActions} getRowId={(row) => row.name} searchFn={matchesSearch} className="space-y-6">
      {rows.length >= SEARCH_MIN_ROWS && <DataTable.Search placeholder="Search access grants" className="w-full sm:max-w-xs" />}
      <ScrollFrame className="fleet-table overflow-hidden rounded-lg border" data-testid="fleet-plugin-assignment-table">
        <DataTable.Content
          emptyMessage={
            <Text as="p" textColor="muted" className="py-8 text-center">
              No access grants match your search.
            </Text>
          }
        />
      </ScrollFrame>
    </DataTable.Client>
  );
}
