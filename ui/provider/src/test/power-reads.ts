// The Device page's power reads: power operations, custody, the caller's
// identity, the permission to power, to qualify, to wipe and to
// recover, and the wipe requests and recoveries. Tests that count inventory reads count these apart.
export function isPowerRead(url: string, init?: RequestInit) {
  return /\/(devicepoweroperations|devicewiperequests|devicereleaserecoveries|devicecustodies)\b|selfsubjectreviews/.test(url) || (url.includes('selfsubjectaccessreviews') && /"device(poweroperations|commissionings|wiperequests|releaserecoveries)"/.test(String(init?.body ?? '')));
}

// The Devices list and Device page's capacity reads: the Capacity and
// Offerings tabs' MachineCapacities, MachineAllocations and MachineOfferings.
// Tests that count inventory reads count these apart.
export function isCapacityRead(url: string) {
  return /\/apis\/(provider\.)?metal\.datumapis\.com\//.test(url);
}

// The Device page's network traffic read: one metrics query per Device.
// Tests that count inventory reads count it apart.
export function isTrafficRead(url: string) {
  return url === '/api/metrics';
}

// The Server page's summary read: Fleet's ServerStatuses, read for every
// server, with or without a sale record. Tests that count inventory reads
// count it apart.
export function isSummaryRead(url: string) {
  return /\/serverstatuses\b/.test(url);
}

/** The Device page's read of what the server itself reported about its network ports. */
export const isHostReportRead = (url: string) => /\/devicehostreports\/[^/?]+$/.test(url);

// The Server page's operations read, for its banner: the six operation kinds, read
// once for every server and filtered to this one. Tests that count inventory
// reads count it apart.
export function isOperationsRead(url: string) {
  return /\/(devicecommissionings|deviceinstallations|devicewipes|devicewiperequests|devicepoweroperations|devicebmcresets)\b/.test(url);
}
