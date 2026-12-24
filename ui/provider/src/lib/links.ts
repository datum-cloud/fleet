// Addresses of the plugin's views, so every page links to a Machine, a
// project, a server's sale record or a Device the same way. `base` is the
// plugin's mount path, `/plugins/<slug>`.

export const machinesHref = (base: string) => `${base}/machines`;

/** The Machines tab narrowed to one consumer project. */
export const projectHref = (base: string, project: string) => `${base}/machines?project=${encodeURIComponent(project)}`;

/** One Machine of a consumer project. */
export const machineHref = (base: string, project: string, namespace: string, name: string) =>
  `${projectHref(base, project)}&namespace=${encodeURIComponent(namespace)}&machine=${encodeURIComponent(name)}`;

/** All servers, optionally narrowed to one pool. */
export const capacityHref = (base: string, pool?: string) => `${base}/servers${pool ? `?pool=${encodeURIComponent(pool)}` : ''}`;

/**
 * The key the Servers page's `server` filter matches: a typed, namespaced
 * identity, so a Device and a sale record that share a name never match each
 * other's links. A server with a Device is found only by `device:`; a sale
 * record no Device backs only by `capacity:`.
 */
export const deviceServerKey = (namespace: string, name: string) => `device:${namespace}/${name}`;
export const capacityServerKey = (namespace: string, name: string) => `capacity:${namespace}/${name}`;
/** A planned slot with no capacity, by its DeviceClaim. */
export const slotServerKey = (namespace: string, name: string) => `slot:${namespace}/${name}`;

/** All servers narrowed to one server, by its key (deviceServerKey or capacityServerKey). */
export const serverHref = (base: string, key: string) => `${base}/servers?server=${encodeURIComponent(key)}`;

/** A Device's inventory record. */
export const deviceHref = (base: string, namespace: string, name: string) =>
  `${base}/inventory?kind=Device&record=${encodeURIComponent(name)}&namespace=${encodeURIComponent(namespace)}`;

/** A Device's inventory record opened on its Hardware & management tab, where its discovery and commissioning are. */
export const deviceHardwareHref = (base: string, namespace: string, name: string) => `${deviceHref(base, namespace, name)}&tab=hardware`;

/** The staff portal's own page for a customer project, outside the plugin's base path. */
export const customerProjectHref = (project: string) => `/customers/projects/${encodeURIComponent(project)}`;

/** The Offerings page, optionally narrowed to one offering and its access grants. */
export const offeringHref = (base: string, offering?: string) => (offering ? `${base}/offerings?offering=${encodeURIComponent(offering)}` : `${base}/offerings`);

/** The Offerings page narrowed to the offerings that sell one pool. */
export const offeringsForPoolHref = (base: string, pool: string) => `${base}/offerings?pool=${encodeURIComponent(pool)}`;

/** The Offerings page's Hardware profiles tab. */
export const profilesHref = (base: string) => `${base}/offerings?tab=profiles`;

/** The Devices list narrowed to servers with no sale record, where each can be registered. */
export const unregisteredServersHref = (base: string) => `${base}/inventory?kind=Device&capacity=not-capacity`;

/**
 * The project's own Machines page in the staff portal: the plugin's
 * project-scoped mount, `/customers/projects/<project>/plugins/<slug>`.
 * `base` is the plugin's `/plugins/<slug>`, so the slug is the one the host
 * mounted this page under.
 */
export const projectMachinesHref = (base: string, project: string) => `${customerProjectHref(project)}${base}`;

/** One Machine on its project's own Machines page. */
export const projectMachineHref = (base: string, project: string, namespace: string, name: string) =>
  `${projectMachinesHref(base, project)}/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}`;

/** A rack's Elevation in Inventory, with one Device selected on it when named, so the link lands on its slot. */
export const rackElevationHref = (base: string, namespace: string, rack: string, device?: string) =>
  `${base}/inventory?kind=Rack&record=${encodeURIComponent(rack)}&namespace=${encodeURIComponent(namespace)}${device ? `&tab=elevation&selectedKind=Device&selected=${encodeURIComponent(device)}` : ''}`;
