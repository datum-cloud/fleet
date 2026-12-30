// The preview's server summaries. summaries.json is what Fleet's projector
// derives from the preview's own records (see server-status-fixtures.test.ts
// and internal/serverstatus TestUIFixtures); nothing here computes a verdict.
// The preview's writes (Reserve, Set Location) change the sale records but
// not these summaries, which stay as generated until the page reloads.

import type { RawServerStatus } from './server-status';
import summaries from './server-status-fixtures/summaries.json';

/** The instant the summaries were derived at. */
export const FIXTURE_NOW = '2026-12-01T12:00:00Z';

/** The summaries, with their times moved to now so they read as fresh. */
export function fixtureServerStatuses(now = Date.now()): RawServerStatus[] {
  const shift = now - Date.parse(FIXTURE_NOW);
  const moved = (time?: string) => time && new Date(Date.parse(time) + shift).toISOString().replace(/\.\d{3}Z$/, 'Z');
  return (summaries.items as unknown as RawServerStatus[]).map((item) => {
    const status = structuredClone(item);
    if (status.status) {
      status.status.computedAt = moved(status.status.computedAt)!;
      if (status.status.stageSince) status.status.stageSince = moved(status.status.stageSince);
      const os = status.status.operatingSystem;
      if (os?.installedAt) os.installedAt = moved(os.installedAt);
      if (os?.since) os.since = moved(os.since);
    }
    return status;
  });
}
