// Shared by ui/consumer and ui/provider. Keep this file free of package
// imports: each plugin has its own node_modules, and a bare import here would
// not resolve from either. Only the components in ui/shared/ui import packages.

import type { List } from './fleet-api';

export const PAGE_LIMIT = 100;
// 100,000 items. A list still going after this is not going to end.
const MAX_PAGES = 1_000;
const MAX_RESTARTS = 2;

const isExpired = (error: unknown) => (error as { status?: number } | undefined)?.status === 410;

/**
 * Every item of a Kubernetes list, page by page. It returns the whole list or
 * throws, never the pages read so far: a missing item would read as one that
 * does not exist.
 *
 * A continue token the API server has expired (410) starts the list again
 * from its first page. A token seen twice, or a list that does not end, fails
 * the read. `readPage` throws an error that carries the HTTP status as
 * `status`; `fail` makes the plugin's own error for a list that never ends.
 */
export async function readAllPages<T>(
  path: string,
  readPage: (path: string) => Promise<List<T>>,
  fail: (message: string) => Error
): Promise<T[]> {
  let items: T[] = [];
  let token = '';
  let restarts = 0;
  const seen = new Set<string>();
  const first = `${path}${path.includes('?') ? '&' : '?'}limit=${PAGE_LIMIT}`;
  for (let pages = 0; pages < MAX_PAGES; pages++) {
    let page: List<T>;
    try {
      page = await readPage(token ? `${first}&continue=${encodeURIComponent(token)}` : first);
    } catch (error) {
      if (!token || !isExpired(error) || restarts === MAX_RESTARTS) throw error;
      restarts++;
      items = [];
      token = '';
      seen.clear();
      continue;
    }
    items.push(...(page.items ?? []));
    token = page.metadata?.continue ?? '';
    if (!token) return items;
    if (seen.has(token)) throw fail(`Pagination repeated: ${path}`);
    seen.add(token);
  }
  throw fail(`Pagination did not end: ${path}`);
}
