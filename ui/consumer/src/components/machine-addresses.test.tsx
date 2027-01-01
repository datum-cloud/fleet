// The server's own addresses (status.addresses): the primary on the server
// card with Copy, every address but a loopback on the Network card, and
// nothing extra without any. ui/shared/addresses.ts is tested here too.

import { NetworkCard } from './network-card';
import { ServerCard } from './server-card';
import { FIXTURE_MACHINES } from '../lib/fixtures';
import { toMachine, toMachineDetail, type RawMachine } from '../types';
import { customerAddresses, isHostRoute, isInternal, readDeviceAddresses, readMachineAddresses } from '../../../shared/addresses';
import type { MachineAddress } from '../../../shared/fleet-api';
import { COMMAND_WORDS, NETWORK_WORDS } from '../../../shared/wording';
import { render, screen, within } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

const BOUND = FIXTURE_MACHINES[0];
const PENDING = FIXTURE_MACHINES[1];

const withAddresses = (raw: RawMachine, addresses: MachineAddress[]): RawMachine => ({ ...raw, status: { ...raw.status, addresses } });

const DUAL: MachineAddress[] = [
  { address: '2001:db8::10', prefixLength: 64, family: 'IPv6' },
  { address: '198.51.100.20', prefixLength: 24, family: 'IPv4' },
  { address: '203.0.113.10', prefixLength: 24, family: 'IPv4', primary: true },
];

function show(raw: RawMachine) {
  const machine = toMachineDetail(raw);
  render(
    <>
      <ServerCard machine={machine} />
      <NetworkCard machine={machine} />
    </>
  );
}

const figure = () => screen.getByTestId('fleet-plugin-figure-network');
const rows = () => within(screen.getByTestId('fleet-plugin-server-addresses')).getAllByTestId('fleet-plugin-server-address');

describe('readMachineAddresses', () => {
  it('puts the primary first, then IPv4 before IPv6, otherwise as recorded', () => {
    expect(readMachineAddresses(DUAL).map((a) => a.address)).toEqual(['203.0.113.10', '198.51.100.20', '2001:db8::10']);
  });

  it('drops an entry still being written, and reads nothing from an absent list', () => {
    expect(readMachineAddresses([{ family: 'IPv4' } as MachineAddress])).toEqual([]);
    expect(readMachineAddresses(undefined)).toEqual([]);
  });
});

describe('readDeviceAddresses', () => {
  it('splits CIDR into the address and its prefix and keeps the interface', () => {
    expect(
      readDeviceAddresses([
        { address: '2001:db8:5::7/64', family: 'IPv6', interface: 'bond0' },
        { address: '192.0.2.7/26', family: 'IPv4', interface: 'bond0', primary: true },
        { address: '198.51.100.7', family: 'IPv4' },
      ])
    ).toEqual([
      { address: '192.0.2.7', prefixLength: 26, family: 'IPv4', interface: 'bond0', primary: true },
      { address: '198.51.100.7', prefixLength: undefined, family: 'IPv4', interface: undefined, primary: false },
      { address: '2001:db8:5::7', prefixLength: 64, family: 'IPv6', interface: 'bond0', primary: false },
    ]);
  });
});

// A server on a routed site: public and internal networks, and a loopback of each family.
const ROUTED: MachineAddress[] = [
  { address: '10.0.0.5', prefixLength: 28, family: 'IPv4' },
  { address: '203.0.113.3', prefixLength: 32, family: 'IPv4' },
  { address: '203.0.113.21', prefixLength: 28, family: 'IPv4', primary: true },
  { address: '2001:db8::3', prefixLength: 128, family: 'IPv6' },
  { address: '2001:db8:2::21', prefixLength: 64, family: 'IPv6', primary: true },
  { address: 'fd00::5', prefixLength: 64, family: 'IPv6' },
];

describe('isInternal', () => {
  it.each([
    ['10.0.0.5', 'IPv4'],
    ['172.16.0.1', 'IPv4'],
    ['172.31.255.255', 'IPv4'],
    ['192.168.0.1', 'IPv4'],
    ['100.64.0.1', 'IPv4'],
    ['fd00::5', 'IPv6'],
    ['FC00::1', 'IPv6'],
  ] as const)('reads %s as internal', (address, family) => {
    expect(isInternal({ address, family })).toBe(true);
  });

  it.each([
    ['203.0.113.21', 'IPv4'],
    ['172.32.0.1', 'IPv4'],
    ['100.128.0.1', 'IPv4'],
    ['2001:db8::1', 'IPv6'],
    ['fe80::1', 'IPv6'],
    ['fe80::1%eth0', 'IPv6'],
    // Not unique local: the first group has fewer than four digits.
    ['fd1::1', 'IPv6'],
    ['fc:1::1', 'IPv6'],
    // An IPv4-mapped address is read as IPv6, not by its IPv4 part.
    ['::ffff:10.0.0.5', 'IPv6'],
    ['10..0.5', 'IPv4'],
    ['0x0a.0.0.5', 'IPv4'],
  ] as const)('reads %s as public', (address, family) => {
    expect(isInternal({ address, family })).toBe(false);
  });
});

describe('customerAddresses', () => {
  it('drops a host route that is not the primary, and puts public before internal', () => {
    expect(customerAddresses(readMachineAddresses(ROUTED)).map((a) => a.address)).toEqual(['203.0.113.21', '2001:db8:2::21', '10.0.0.5', 'fd00::5']);
  });

  it('keeps a primary that is a host route, and an address of unknown prefix', () => {
    const kept = readMachineAddresses([
      { address: '203.0.113.3', prefixLength: 32, family: 'IPv4', primary: true },
      { address: '198.51.100.7', family: 'IPv4' } as MachineAddress,
    ]);
    expect(customerAddresses(kept).map((a) => a.address)).toEqual(['203.0.113.3', '198.51.100.7']);
  });

  it('keeps every host route when the server has no primary', () => {
    const none = ROUTED.map(({ primary: _, ...a }) => a);
    expect(customerAddresses(readMachineAddresses(none))).toHaveLength(ROUTED.length);
  });

  it('reads a host route by its family', () => {
    expect(isHostRoute({ family: 'IPv4', prefixLength: 32 })).toBe(true);
    expect(isHostRoute({ family: 'IPv6', prefixLength: 128 })).toBe(true);
    expect(isHostRoute({ family: 'IPv6', prefixLength: 32 })).toBe(false);
    expect(isHostRoute({ family: 'IPv4', prefixLength: 128 })).toBe(false);
    expect(isHostRoute({ family: 'IPv4' })).toBe(false);
  });
});

describe('Machine addresses', () => {
  it('shows the primary on the server card with Copy, and the port count beside it', () => {
    show(withAddresses(BOUND, DUAL));
    expect(within(figure()).getByText('203.0.113.10')).toHaveClass('font-mono');
    expect(within(figure()).getByRole('button', { name: COMMAND_WORDS.copy('203.0.113.10') })).toBeInTheDocument();
  });

  it('lists every address bare, with its family and a muted Primary mark, never a pill', () => {
    show(withAddresses(BOUND, DUAL));
    expect(rows().map((row) => row.textContent)).toEqual([
      `203.0.113.10IPv4${NETWORK_WORDS.primary}${COMMAND_WORDS.copyShort}`,
      `198.51.100.20IPv4${COMMAND_WORDS.copyShort}`,
      `2001:db8::10IPv6${COMMAND_WORDS.copyShort}`,
    ]);
    const mark = within(rows()[0]).getByText(NETWORK_WORDS.primary);
    expect(mark).toHaveClass('text-muted-foreground');
    expect(mark).not.toHaveClass('fleet-chip');
    // Copy takes the bare address, not the prefix.
    expect(within(rows()[2]).getByRole('button', { name: COMMAND_WORDS.copy('2001:db8::10') })).toBeInTheDocument();
  });

  it('shows an IPv6-only server by its IPv6 address', () => {
    show(withAddresses(BOUND, [{ address: '2001:db8:1::5', prefixLength: 64, family: 'IPv6', primary: true }]));
    expect(within(figure()).getByText('2001:db8:1::5')).toBeInTheDocument();
    expect(rows().map((row) => row.textContent)).toEqual([`2001:db8:1::5IPv6${NETWORK_WORDS.primary}${COMMAND_WORDS.copyShort}`]);
  });

  it('leaves out the loopbacks and marks the internal addresses, muted', () => {
    show(withAddresses(BOUND, ROUTED));
    expect(rows().map((row) => row.textContent)).toEqual([
      `203.0.113.21IPv4${NETWORK_WORDS.primary}${COMMAND_WORDS.copyShort}`,
      `2001:db8:2::21IPv6${NETWORK_WORDS.primary}${COMMAND_WORDS.copyShort}`,
      `10.0.0.5IPv4${NETWORK_WORDS.internal}${COMMAND_WORDS.copyShort}`,
      `fd00::5IPv6${NETWORK_WORDS.internal}${COMMAND_WORDS.copyShort}`,
    ]);
    const mark = within(rows()[2]).getByText(NETWORK_WORDS.internal);
    expect(mark).toHaveClass('text-muted-foreground');
    expect(mark).not.toHaveClass('fleet-chip');
    expect(screen.queryByText('203.0.113.3')).toBeNull();
  });

  it('adds nothing without addresses: the figure keeps the port count and the card its empty state', () => {
    show(BOUND);
    expect(within(figure()).queryByRole('button')).toBeNull();
    expect(screen.queryByTestId('fleet-plugin-server-addresses')).toBeNull();
    expect(within(screen.getByTestId('fleet-plugin-network')).getByText(NETWORK_WORDS.none)).toBeInTheDocument();
  });

  it('shows no address on a Machine that holds no server', () => {
    show(withAddresses(PENDING, DUAL));
    expect(screen.queryByText('203.0.113.10')).toBeNull();
    expect(screen.queryByTestId('fleet-plugin-server-addresses')).toBeNull();
    expect(toMachine(withAddresses(PENDING, DUAL)).addresses).toEqual([]);
  });

  it('leaves the loopbacks out of the machine list, internal addresses last', () => {
    expect(toMachine(withAddresses(BOUND, ROUTED)).addresses.slice(0, 4)).toEqual(['203.0.113.21', '2001:db8:2::21', '10.0.0.5', 'fd00::5']);
    expect(toMachine(withAddresses(BOUND, ROUTED)).addresses).not.toContain('203.0.113.3');
  });

  it('lists the server address first in the machine list, once', () => {
    const raw = withAddresses(FIXTURE_MACHINES[3], [{ address: '192.0.2.10', prefixLength: 24, family: 'IPv4', primary: true }, ...DUAL.slice(0, 1)]);
    expect(toMachine(raw).addresses).toEqual(['192.0.2.10', '2001:db8::10']);
  });
});
