// Two addresses that share an IP: one row each, with keys of their own.

import { NetworkCard } from './network-card';
import { FIXTURE_MACHINES } from '../lib/fixtures';
import { toMachineDetail, type RawMachine } from '../types';
import type { MachineAddress } from '../../../shared/fleet-api';
import { render, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';

const BOUND = FIXTURE_MACHINES[0];
const withAddresses = (addresses: MachineAddress[]): RawMachine => ({ ...BOUND, status: { ...BOUND.status, addresses } });

afterEach(() => vi.restoreAllMocks());

it('gives one IP under two prefixes a row each, without duplicate keys', () => {
  const errors = vi.spyOn(console, 'error').mockImplementation(() => {});
  render(
    <NetworkCard
      machine={toMachineDetail(
        withAddresses([
          { address: '203.0.113.10', prefixLength: 24, family: 'IPv4' },
          { address: '203.0.113.10', prefixLength: 28, family: 'IPv4' },
        ])
      )}
    />
  );
  expect(screen.getAllByTestId('fleet-plugin-server-address')).toHaveLength(2);
  expect(errors).not.toHaveBeenCalled();
});
