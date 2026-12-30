// FIXTURES ONLY. Activity for the fixture Machines, shaped like the activity
// API's ActivityQuery results, with the sentences Fleet's ActivityPolicies
// write (test/activity-policies has the same sentences as expectations). The
// requests are audit entries by people; the results are Datum's Events on the
// Machine, with the Installation as `related`.

import type { Activity, ActivityClient, ActivityListRequest } from '@datum-cloud/datum-ui/activity';
import { fixtureInstallList } from './install-fixtures';
import { fixtureMachines } from './fixtures';
import type { Installation } from '../../../shared/installation-api';
import { METAL_GROUP } from '../../../shared/machine-activity';

const ALICE = { name: 'alice@example.com', uid: 'user-alice' };
const BOB = { name: 'bob@example.com', uid: 'user-bob' };
/** The viewer in fixture renders, so Alice's own entries read "You". */
export const FIXTURE_VIEWER = { uid: ALICE.uid, email: ALICE.name };

const IMAGE_LABELS: Record<string, string> = {
  'debian-12': 'Debian 12',
  'debian-11': 'Debian 11',
  'ubuntu-24-04': 'Ubuntu 24.04',
  'ubuntu-22-04': 'Ubuntu 22.04',
};

const RESULT_REASONS: Record<string, { reason: string; suffix?: string }> = {
  Installed: { reason: 'InstallSucceeded' },
  Failed: { reason: 'InstallFailed', suffix: 'Install failed' },
  NotAccepted: { reason: 'InstallNotAccepted', suffix: 'Install not accepted' },
  NotConfirmed: { reason: 'InstallNotConfirmed', suffix: 'Install not confirmed' },
  Interrupted: { reason: 'InstallInterrupted', suffix: 'Install interrupted' },
  Cancelled: { reason: 'InstallCancelled', suffix: 'Install cancelled' },
};

type Person = typeof ALICE;
type Ref = { kind: string; name: string; uid?: string };

const ref = (kind: string, name: string, uid?: string) => ({ apiGroup: METAL_GROUP, apiVersion: 'v1alpha1', kind, name, namespace: 'default', ...(uid && { uid }) });
const userLink = (person: Person) => ({ marker: person.name, resource: { apiGroup: 'iam.miloapis.com', kind: 'User', name: person.uid } });
const link = (marker: string, target: Ref) => ({ marker, resource: ref(target.kind, target.name, target.uid) });
const article = (label: string) => (/^[AEIOUaeiou]/.test(label) ? 'an' : 'a');
const at = (time: string | undefined, seconds = 0) => new Date(Date.parse(time ?? '') + seconds * 1000).toISOString();

let serial = 0;
function entry(
  kind: 'audit' | 'event',
  time: string,
  summary: string,
  resource: Ref,
  links: Activity['spec']['links'],
  person?: Person,
  related?: Ref
): Activity {
  serial += 1;
  return {
    apiVersion: 'activity.miloapis.com/v1alpha1',
    kind: 'Activity',
    metadata: { name: `act-fixture-${serial}`, namespace: 'default', uid: `act-uid-${serial}`, creationTimestamp: time },
    spec: {
      summary,
      changeSource: person ? 'human' : 'system',
      actor: person
        ? { type: 'user', name: person.name, uid: person.uid, email: person.name }
        : { type: 'controller', name: 'metal.datumapis.com/platform' },
      resource: ref(resource.kind, resource.name, resource.uid),
      links,
      ...(related && { related: [ref(related.kind, related.name, related.uid)] }),
      ...(person && { interface: { type: 'console' } }),
      tenant: { type: 'project', name: 'project-a' },
      origin: { type: kind, id: `origin-${serial}` },
    },
  };
}

function installEntries(machine: Ref, install: Installation, person: Person): Activity[] {
  const label = install.metadata.annotations?.['metal.datumapis.com/image-display-name'] ?? IMAGE_LABELS[install.spec.imageRef.name] ?? install.spec.imageRef.name;
  const self = { kind: 'Installation', name: install.metadata.name, uid: install.metadata.uid };
  const reinstall = install.spec.expectedPredecessor?.type === 'Installation';
  const verb = reinstall ? 'reinstall' : 'install';
  const machineLink = link(machine.name, { kind: 'Machine', name: machine.name });
  // The create's objectRef names the Installation; only the image label's link carries its UID.
  const out = [
    entry('audit', at(install.metadata.creationTimestamp), `${person.name} started ${article(label)} ${label} ${verb} on ${machine.name}`, { kind: 'Installation', name: self.name }, [userLink(person), link(label, self), machineLink], person),
  ];
  const status = install.status;
  const result = status?.outcome?.result && RESULT_REASONS[status.outcome.result];
  if (!result) return out;
  const resultLinks = [userLink(person), link(label, self), link(machine.name, machine)];
  const ended = at(status.completedAt ?? install.metadata.creationTimestamp, status.completedAt ? 0 : 60);
  out.push(
    entry(
      'event',
      ended,
      result.suffix
        ? `${person.name} started ${article(label)} ${label} ${verb} on ${machine.name} · ${result.suffix}`
        : `${person.name} ${reinstall ? 'reinstalled' : 'installed'} ${label} on ${machine.name}`,
      machine,
      resultLinks,
      undefined,
      self
    )
  );
  if (status.phase === 'Replaced' && status.replacedAt) {
    out.push(entry('event', at(status.replacedAt), `${person.name} ${reinstall ? 'reinstalled' : 'installed'} ${label} on ${machine.name} · Replaced`, machine, resultLinks, undefined, self));
  }
  return out;
}

/** Every fixture Machine's activity, newest first. */
export function fixtureActivities(): Activity[] {
  serial = 0;
  const installs = fixtureInstallList();
  const out: Activity[] = [];
  for (const raw of fixtureMachines.list()) {
    const { name, uid, creationTimestamp, deletionTimestamp } = raw.metadata;
    const machine = { kind: 'Machine', name, uid };
    // A request names the Machine from the audit's objectRef, which has no UID.
    const named = { kind: 'Machine', name };
    const own = link(name, named);
    out.push(entry('audit', at(creationTimestamp), `${ALICE.name} requested ${name}`, named, [userLink(ALICE), own], ALICE));
    const mine = installs.filter((install) => install.status?.machineUID === uid);
    mine.forEach((install, index) => out.push(...installEntries(machine, install, index % 2 ? BOB : ALICE)));
    if (raw.status?.power?.observedAt) {
      out.push(entry('audit', at(raw.status.power.observedAt, -120), `${BOB.name} set the power of ${name} to ${raw.status.power.state}`, named, [userLink(BOB), own], BOB));
    }
    if (deletionTimestamp) {
      out.push(entry('audit', at(deletionTimestamp), `${ALICE.name} started a release of ${name}`, named, [userLink(ALICE), own], ALICE));
    }
  }
  return out.sort((a, b) => Date.parse(b.metadata.creationTimestamp ?? '') - Date.parse(a.metadata.creationTimestamp ?? ''));
}

// The UIDs and Machine name a Machine's History filter names (ui/shared/machine-activity.ts).
const filterUIDs = (filter: string | undefined) => new Set([...(filter ?? '').matchAll(/'([^']*)' in spec\.relatedUIDs/g)].map((m) => m[1]));
const filterName = (filter: string | undefined) => /spec\.resource\.kind == 'Machine' && spec\.resource\.name == '([^']*)'/.exec(filter ?? '')?.[1];

function relatedUIDs(activity: Activity): string[] {
  const { resource, related = [], links = [] } = activity.spec;
  return [resource.uid, ...related.map((r) => r.uid), ...links.map((l) => l.resource.uid)].filter((uid): uid is string => !!uid);
}

/** An in-memory activity API over the given entries, filtered as a Machine's History asks. */
export function fixtureActivityClient(activities: () => Activity[] = fixtureActivities): ActivityClient {
  return {
    list: async ({ filter, limit }: ActivityListRequest) => {
      const uids = filterUIDs(filter);
      const name = filterName(filter);
      const named = (activity: Activity) => activity.spec.resource.kind === 'Machine' && activity.spec.resource.name === name;
      const items = activities().filter((activity) => !uids.size || named(activity) || relatedUIDs(activity).some((uid) => uids.has(uid)));
      return { items: items.slice(0, limit) };
    },
  };
}
