// The Machine's History: the platform's Activity feed, scoped to the Machine
// and its installs, one row per operation. Wired as cloud-portal wires its
// resource Activity panels (PortalActivityPanel): compact, day headers, live,
// and a row opens on the project's Activity page.

import { usePluginBase } from './machines-page';
import { belongsTo, type Install } from '../installs';
import { activityClient } from '../lib/activity';
import type { MachineDetail } from '../types';
import { foldMachineActivity, machineActivityFilter, MACHINE_ACTIVITY_KINDS, METAL_GROUP } from '../../../shared/machine-activity';
import { MACHINE_PAGE_WORDS } from '../../../shared/wording';
import {
  Activity,
  useActivityFeed,
  writeActivityUrlState,
  type ActivityClient,
  type ActivityCurrentUser,
  type ActivityFeed,
  type ActivityFilters,
  type ActivityLinkResolver,
  type ActivityScope,
  type ActivityTimeRange,
} from '@datum-cloud/datum-ui/activity';
import { Card, CardContent } from '@datum-cloud/datum-ui/card';
import { useCallback, useMemo } from 'react';
import { Link, useNavigate } from 'react-router';

const WORDS = MACHINE_PAGE_WORDS.history;

// A compact feed keeps each sentence to one line. Here a sentence wraps, so an
// outcome such as "· Install failed" stays visible on a phone.
const HISTORY_CSS = '.fleet-history [data-slot="activity-item"] > p { white-space: normal; overflow: visible; text-overflow: clip; }';

/** Rows shown. Twice as many are read, so a request finds its result to fold into. */
export const HISTORY_ROWS = 8;
const PAGE_SIZE = HISTORY_ROWS * 3;
// The activity API caps one query at 30 days (and keeps 60), so reach as far
// back as it allows instead of the 7-day default.
const TIME_RANGE: ActivityTimeRange = { start: 'now-30d' };
// Datum's results are system activity, so none is hidden.
const FILTERS: ActivityFilters = { kinds: MACHINE_ACTIVITY_KINDS, changeSource: 'all' };

/** The signed-in user as the host passes it to plugin components (cloud-portal's PluginCurrentUser). */
export interface PluginCurrentUser {
  uid?: string;
  email?: string;
}

/** The project's Activity page, with these feed settings in its address. */
export function projectActivityHref(projectId: string, state: Parameters<typeof writeActivityUrlState>[1]): string {
  const query = writeActivityUrlState(new URLSearchParams(), state).toString();
  return `/project/${encodeURIComponent(projectId)}/activity${query ? `?${query}` : ''}`;
}

export function MachineHistory({
  projectId,
  machine,
  installs,
  installsRead,
  currentUser,
  client = activityClient,
}: {
  projectId: string;
  machine: MachineDetail;
  installs: Install[] | undefined;
  /** The installs were read or failed to be: either way the feed stops waiting for them. */
  installsRead: boolean;
  currentUser?: PluginCurrentUser;
  client?: ActivityClient;
}) {
  const base = usePluginBase();
  const navigate = useNavigate();
  const scope = useMemo<ActivityScope>(() => ({ type: 'project', projectId }), [projectId]);
  const installationUIDs = (installs ?? []).filter((install) => belongsTo(machine, install)).flatMap((install) => (install.uid ? [install.uid] : []));
  const extra = machine.uid ? machineActivityFilter(machine.uid, installationUIDs) : undefined;
  const viewer = useMemo<ActivityCurrentUser | undefined>(
    () => (currentUser?.uid || currentUser?.email ? { uid: currentUser.uid, email: currentUser.email } : undefined),
    [currentUser?.uid, currentUser?.email]
  );

  const read = useActivityFeed({
    client,
    scope,
    filters: FILTERS,
    extra,
    timeRange: TIME_RANGE,
    pageSize: PAGE_SIZE,
    paginate: false,
    live: true,
    // Waits for the installs, so their entries come in the first read.
    enabled: !!extra && installsRead,
  });
  const feed = useMemo<ActivityFeed>(() => ({ ...read, activities: foldMachineActivity(read.activities) }), [read]);

  // The Machine opens its page; an install has no page of its own yet, so its label stays text.
  const resolveLink = useCallback<ActivityLinkResolver>(
    ({ resource }) => (resource.kind === 'Machine' && (resource.apiGroup ?? METAL_GROUP) === METAL_GROUP ? { href: `${base}/${encodeURIComponent(resource.name)}` } : null),
    [base]
  );
  const open = useCallback(
    (activity: { metadata: { name: string } }) => void navigate(projectActivityHref(projectId, { selectedName: activity.metadata.name })),
    [navigate, projectId]
  );

  return (
    <Card size="sm" className="fleet-history min-w-0" data-testid="fleet-plugin-machine-history">
      <style>{HISTORY_CSS}</style>
      <CardContent className="flex flex-col gap-2">
        <h2 className="text-base font-semibold">{WORDS.title}</h2>
        <Activity.Root
          client={client}
          scope={scope}
          extra={extra}
          lockedFilters={FILTERS}
          defaultFilters={FILTERS}
          defaultTimeRange={TIME_RANGE}
          pageSize={PAGE_SIZE}
          defaultLive
          feed={feed}
          resolveLink={resolveLink}
          linkComponent={Link}
          currentUser={viewer}
          className="[--activity-surface:var(--card)]">
          <Activity.Feed
            density="compact"
            dayHeaders
            // Times of day under each day's header: rows are compared with each other.
            timestamp="clock"
            limit={HISTORY_ROWS}
            onItemClick={open}
            viewAll={{ href: projectActivityHref(projectId, { filters: { names: [machine.name] } }), label: WORDS.viewAll }}
            emptyState={<p className="text-muted-foreground py-2 text-sm">{WORDS.empty}</p>}
            aria-label={WORDS.label}
          />
        </Activity.Root>
      </CardContent>
    </Card>
  );
}
