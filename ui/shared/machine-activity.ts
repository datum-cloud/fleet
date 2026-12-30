// A Machine's History, read from the platform's Activity: which entries belong
// to the Machine, and how a request folds into its result so each operation is
// one row. Fleet's ActivityPolicies (hack/activity-policies) write the
// sentences; this only picks and pairs entries.
//
// The types are the subset of datum-ui's Activity this reads, so both plugins
// can use it whatever datum-ui version each one has.

export interface ActivityResource {
  apiGroup?: string;
  kind: string;
  name: string;
  namespace?: string;
  uid?: string;
}

export interface ActivityEntry {
  metadata: { name: string; creationTimestamp?: string };
  spec: {
    summary: string;
    changeSource: string;
    actor: { type: string; name: string; uid?: string; email?: string; displayName?: string };
    resource: ActivityResource;
    links?: { marker: string; resource: ActivityResource }[];
    related?: ActivityResource[];
    origin?: { type: string; id: string };
    interface?: { type: string; client?: string };
  };
}

export const METAL_GROUP = 'metal.datumapis.com';

/** The kinds a Machine's History reads: the Machine and its installs. */
export const MACHINE_ACTIVITY_KINDS = ['Machine', 'Installation'];

const cel = (value: string) => `'${value.replace(/\\/g, '\\\\').replace(/'/g, "\\'")}'`;

export interface MachineRef {
  name: string;
  uid: string;
}

/**
 * The CEL that finds a Machine's entries: any that names the Machine's UID or
 * one of its installs' UIDs in `spec.relatedUIDs`, or that is about the
 * Machine by name. A request's resource comes from the audit's objectRef,
 * which carries no UID for a create or a delete, and an install's request
 * names the Machine without its UID, so it is found by the install's own.
 */
export function machineActivityFilter(machine: MachineRef, installationUIDs: readonly string[] = []): string {
  const uids = [machine.uid, ...[...new Set(installationUIDs)].filter((uid) => uid && uid !== machine.uid).sort()];
  const byName = `(spec.resource.kind == 'Machine' && spec.resource.name == ${cel(machine.name)})`;
  return [...uids.map((uid) => `${cel(uid)} in spec.relatedUIDs`), byName].join(' || ');
}

const isEvent = (entry: ActivityEntry) => entry.spec.origin?.type === 'event';
const time = (entry: ActivityEntry) => Date.parse(entry.metadata.creationTimestamp ?? '') || 0;
const isInstallation = (resource: ActivityResource | undefined) =>
  resource?.kind === 'Installation' && (resource.apiGroup ?? METAL_GROUP) === METAL_GROUP;

// The Installation an install request created. Its resource comes from the
// audit's objectRef, which a create names but carries no UID for; the image
// label links the created object with its UID.
function requestedInstallation(entry: ActivityEntry): ActivityResource | undefined {
  if (isEvent(entry) || !isInstallation(entry.spec.resource)) return undefined;
  if (!/ (re)?install on /.test(entry.spec.summary)) return undefined;
  const linked = entry.spec.links?.find((link) => isInstallation(link.resource))?.resource;
  return { ...entry.spec.resource, uid: entry.spec.resource.uid ?? linked?.uid, name: entry.spec.resource.name || linked?.name || '' };
}

// By UID where both carry one, else by name: a request's resource often has no UID.
const sameResource = (a: ActivityResource, b: ActivityResource) => (a.uid && b.uid ? a.uid === b.uid : !!a.name && a.name === b.name);

// The actor's link where the sentence opens with it.
function leadingActorLink(entry: ActivityEntry) {
  return entry.spec.links?.find((link) => entry.spec.summary.startsWith(link.marker) && link.resource.kind === 'User');
}

const RELEASE_REQUEST = / started a release of /;
const RELEASED = /^Datum released /;
const DATUM = 'Datum';

/** One row: the request's actor and time, the result's sentence. */
function folded(request: ActivityEntry, result: ActivityEntry, spec: Partial<ActivityEntry['spec']> = {}): ActivityEntry {
  return {
    ...result,
    metadata: { ...result.metadata, creationTimestamp: request.metadata.creationTimestamp ?? result.metadata.creationTimestamp },
    spec: {
      ...result.spec,
      actor: request.spec.actor,
      changeSource: request.spec.changeSource,
      interface: request.spec.interface,
      ...spec,
    },
  };
}

/**
 * One row per operation, newest first. An install's result takes its
 * request's place: it already names the requester, and only an outcome other
 * than success adds a suffix; an install's newest result is its only row. A release reads with the requester's name in
 * place of Datum ("You released web-1"). A request with no result yet, and
 * every other entry, stays as written. Rows keep the request's actor and time.
 */
export function foldMachineActivity<T extends ActivityEntry>(entries: readonly T[]): T[] {
  const used = new Set<ActivityEntry>();
  // Installs that have their row: an older result of the same install, such as
  // its success before it was replaced, adds none.
  const done: ActivityResource[] = [];
  const rows: ActivityEntry[] = [];
  const requests = entries.map((entry) => ({ entry, installation: requestedInstallation(entry) }));
  for (const entry of entries) {
    if (used.has(entry)) continue;
    if (isEvent(entry)) {
      const installation = entry.spec.related?.find(isInstallation);
      if (installation && done.some((d) => sameResource(d, installation))) continue;
      if (installation) done.push(installation);
      const request = installation && requests.find((r) => !used.has(r.entry) && r.installation && sameResource(r.installation, installation))?.entry;
      if (request) {
        used.add(request);
        rows.push(folded(request, entry));
        continue;
      }
      if (RELEASED.test(entry.spec.summary)) {
        // The newest release request before the result.
        const release = entries.find((r) => !used.has(r) && !isEvent(r) && sameResource(r.spec.resource, entry.spec.resource) && RELEASE_REQUEST.test(r.spec.summary) && time(r) <= time(entry));
        if (release) {
          used.add(release);
          const actor = leadingActorLink(release);
          rows.push(
            actor
              ? folded(release, entry, {
                  summary: actor.marker + entry.spec.summary.slice(DATUM.length),
                  links: [actor, ...(entry.spec.links ?? [])],
                })
              : folded(release, entry)
          );
          continue;
        }
      }
    }
    rows.push(entry);
  }
  return (rows as T[])
    .map((row, order) => ({ row, order }))
    .sort((a, b) => time(b.row) - time(a.row) || a.order - b.order)
    .map(({ row }) => row);
}
