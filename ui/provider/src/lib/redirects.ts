// Old page paths that moved, and where each one goes now. Pages that moved
// keep their manifest entry and render a redirect, so bookmarks and links
// written before the rail changed still open the right view.

/** The page path one level up from `pathname`, with `to` in place of its last segment. */
function sibling(pathname: string, to: string) {
  return pathname.replace(/\/[^/]+\/?$/, `/${to}`);
}

/**
 * Catalog moved into Inventory as Hardware models. Its query keeps working:
 * a kind and record open the same record; with no kind, Manufacturers open.
 */
export function catalogRedirect(pathname: string, search: string) {
  const params = new URLSearchParams(search);
  if (!params.get('kind')) params.set('kind', 'Manufacturer');
  return `${sibling(pathname, 'inventory')}?${params}`;
}

/** Profiles moved into Offerings as the Hardware profiles tab. */
export function profilesRedirect(pathname: string, search: string) {
  const params = new URLSearchParams(search);
  params.set('tab', 'profiles');
  return `${sibling(pathname, 'offerings')}?${params}`;
}
