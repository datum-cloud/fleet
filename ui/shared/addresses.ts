// A server's own addresses, as both portals show them: the Machine's
// status.addresses (bare IP and prefix length) and the Device's spec.addresses
// (CIDR). Primary first, then IPv4 before IPv6, otherwise as recorded.

import type { AddressFamily, DeviceAddress, MachineAddress } from './fleet-api';

export interface AddressView {
  /** The bare IP: what a customer connects to and copies. */
  address: string;
  prefixLength?: number;
  family?: AddressFamily;
  interface?: string;
  primary: boolean;
}

const familyOf = (address: string, family?: string): AddressFamily | undefined =>
  family === 'IPv4' || family === 'IPv6' ? family : address.includes(':') ? 'IPv6' : address.includes('.') ? 'IPv4' : undefined;

const rank = (a: AddressView) => (a.primary ? 0 : 2) + (a.family === 'IPv6' ? 1 : 0);

/** Primary first, then IPv4 before IPv6; a stable sort keeps the recorded order otherwise. */
export function sortAddresses(addresses: AddressView[]): AddressView[] {
  return [...addresses].sort((a, b) => rank(a) - rank(b));
}

/** The address with its prefix, such as 203.0.113.10/24; bare when the prefix is unknown. */
export const cidr = (a: Pick<AddressView, 'address' | 'prefixLength'>) =>
  a.prefixLength === undefined ? a.address : `${a.address}/${a.prefixLength}`;

/** Machine status.addresses. A status still being written may lack a field, so an entry without an address is dropped. */
export function readMachineAddresses(addresses: MachineAddress[] | undefined): AddressView[] {
  return sortAddresses(
    (addresses ?? [])
      .filter((a) => !!a?.address)
      .map((a) => ({
        address: a.address,
        prefixLength: Number.isInteger(a.prefixLength) ? a.prefixLength : undefined,
        family: familyOf(a.address, a.family),
        primary: !!a.primary,
      }))
  );
}

/** Device spec.addresses, split from CIDR into the address and its prefix. */
export function readDeviceAddresses(addresses: DeviceAddress[] | undefined): AddressView[] {
  return sortAddresses(
    (addresses ?? [])
      .filter((a) => !!a?.address)
      .map((a) => {
        const [address, prefix] = a.address.split('/', 2);
        const prefixLength = prefix !== undefined && /^\d+$/.test(prefix) ? Number(prefix) : undefined;
        return {
          address,
          prefixLength,
          family: familyOf(address, a.family),
          interface: a.interface || undefined,
          primary: !!a.primary,
        };
      })
  );
}

/** A host route, a /32 IPv4 or /128 IPv6 address such as a routing loopback. */
export const isHostRoute = (a: Pick<AddressView, 'family' | 'prefixLength'>) =>
  a.prefixLength !== undefined && a.prefixLength === (a.family === 'IPv6' ? 128 : 32);

const v4 = (address: string) => {
  const parts = address.split('.');
  return parts.length === 4 && parts.every((p) => /^\d{1,3}$/.test(p) && Number(p) <= 255) ? parts.map(Number) : undefined;
};

/** Private space: RFC 1918, shared address space (RFC 6598) and IPv6 unique local (RFC 4193). */
export function isInternal(a: Pick<AddressView, 'address' | 'family'>): boolean {
  if (a.family === 'IPv6') return /^f[cd][0-9a-f]{2}:/i.test(a.address);
  const p = v4(a.address);
  if (!p) return false;
  return p[0] === 10 || (p[0] === 172 && p[1] >= 16 && p[1] <= 31) || (p[0] === 192 && p[1] === 168) || (p[0] === 100 && p[1] >= 64 && p[1] <= 127);
}

/**
 * The addresses a customer reaches the server on, as the cloud portal lists
 * them: a host route is a loopback and left out, unless it is the primary or
 * the server has no primary to connect to instead. The primary comes first,
 * then public before internal, otherwise in sortAddresses order.
 */
export function customerAddresses(addresses: AddressView[]): AddressView[] {
  const rank = (a: AddressView) => (a.primary ? 0 : isInternal(a) ? 2 : 1);
  const anyPrimary = addresses.some((a) => a.primary);
  return addresses.filter((a) => a.primary || !anyPrimary || !isHostRoute(a)).sort((a, b) => rank(a) - rank(b));
}

/** The address a customer connects to: the primary, else the first. */
export const primaryAddress = (addresses: AddressView[]): AddressView | undefined =>
  addresses.find((a) => a.primary) ?? addresses[0];
