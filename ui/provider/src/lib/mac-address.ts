/** httpsboot.CanonicalMAC: lower case with colons; undefined when it is not a MAC address. */
export function canonicalMac(value: string): string | undefined {
  const mac = value.toLowerCase().replaceAll('-', ':');
  return /^([0-9a-f]{2}:){5}[0-9a-f]{2}$/.test(mac) ? mac : undefined;
}

/** Whether a canonical address names no single port: all zeros, or a group address. */
export const unusableMac = (mac: string) => mac === '00:00:00:00:00:00' || !!(parseInt(mac.slice(0, 2), 16) & 1);
