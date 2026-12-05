// Addresses of the plugin's views, so every page links to a Machine, a
// project, a server's capacity or a Device the same way. `base` is the
// plugin's mount path, `/plugins/<slug>`.

export const machinesHref = (base: string) => `${base}/machines`;

/** The Machines tab narrowed to one consumer project. */
export const projectHref = (base: string, project: string) => `${base}/machines?project=${encodeURIComponent(project)}`;

/** One Machine of a consumer project. */
export const machineHref = (base: string, project: string, namespace: string, name: string) =>
  `${projectHref(base, project)}&namespace=${encodeURIComponent(namespace)}&machine=${encodeURIComponent(name)}`;

/** The Capacity tab, optionally narrowed to one pool. */
export const capacityHref = (base: string, pool?: string) => (pool ? `${base}?pool=${encodeURIComponent(pool)}` : base);

/** A Device's inventory record. */
export const deviceHref = (base: string, namespace: string, name: string) =>
  `${base}/inventory?kind=Device&record=${encodeURIComponent(name)}&namespace=${encodeURIComponent(namespace)}`;

/** A Device's inventory record opened on its Hardware & management tab, where its discovery and commissioning are. */
export const deviceHardwareHref = (base: string, namespace: string, name: string) => `${deviceHref(base, namespace, name)}&tab=hardware`;

/** The staff portal's own page for a customer project, outside the plugin's base path. */
export const customerProjectHref = (project: string) => `/customers/projects/${encodeURIComponent(project)}`;

/** The Offerings tab, optionally narrowed to one offering and its assignments. */
export const offeringHref = (base: string, offering?: string) => (offering ? `${base}/offerings?offering=${encodeURIComponent(offering)}` : `${base}/offerings`);

/** The Offerings tab narrowed to the offerings that sell one capacity pool. */
export const offeringsForPoolHref = (base: string, pool: string) => `${base}/offerings?pool=${encodeURIComponent(pool)}`;

/** The Profiles tab. */
export const profilesHref = (base: string) => `${base}/profiles`;

/** The Devices list narrowed to servers not registered as capacity, where each can be registered. */
export const unregisteredServersHref = (base: string) => `${base}/inventory?kind=Device&capacity=not-capacity`;

/**
 * The project's own Bare Metal page in the staff portal: the plugin's
 * project-scoped mount, `/customers/projects/<project>/plugins/<slug>`.
 * `base` is the plugin's `/plugins/<slug>`, so the slug is the one the host
 * mounted this page under.
 */
export const projectMachinesHref = (base: string, project: string) => `${customerProjectHref(project)}${base}`;

/** One Machine on its project's own Bare Metal page. */
export const projectMachineHref = (base: string, project: string, namespace: string, name: string) =>
  `${projectMachinesHref(base, project)}/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}`;
