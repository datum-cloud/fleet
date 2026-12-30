// The project's Activity, read through the portal's same-origin proxy as
// cloud-portal's own feed reads it (createActivityHttpClient with the default
// scope paths, which match the portal's control-plane paths).

import { createActivityHttpClient, type ActivityClient } from '@datum-cloud/datum-ui/activity';

// Fixtures are imported only behind this flag, which vite.config.ts compiles to
// false outside `--mode fixtures`, so production bundles drop them.
const USE_FIXTURES = import.meta.env.VITE_FLEET_FIXTURES === 'true';

/** Created once: the scope travels with each request, so one client serves every project. */
export const activityClient: ActivityClient = USE_FIXTURES
  ? { list: async (request, options) => (await import('./activity-fixtures')).fixtureActivityClient().list(request, options) }
  : createActivityHttpClient({ baseUrl: '/api/proxy' });
