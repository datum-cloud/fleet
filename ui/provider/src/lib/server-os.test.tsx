import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { renderHook, waitFor } from '@testing-library/react';
import type { ReactNode } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { MachineOperatingSystem } from '../../../shared/fleet-api';
import { readOsStatus } from '../../../shared/machine-status';
import { heldMachineKey, osRow, osRowOf, useHeldMachineOs } from './server-os';

// Synthetic images and installs only.
const DEBIAN = { name: 'debian-12-20261215', displayName: 'Debian 12', buildDate: '2026-12-15' };
const UBUNTU = { name: 'ubuntu-24-04-20261201', displayName: 'Ubuntu 24.04', buildDate: '2026-12-01' };
const row = (os: MachineOperatingSystem) => osRow(readOsStatus(os, 'staff'));

describe('osRow: the Lifecycle card\'s OS row', () => {
  it('reads an installed image with its build and when', () => {
    expect(row({ state: 'Installed', current: { installationRef: { name: 'i1' }, image: DEBIAN, installedAt: '2026-12-10T09:00:00Z' } }))
      .toEqual({ kind: 'installed', label: 'Debian 12', build: '15 Dec build', installedAt: '2026-12-10T09:00:00Z', name: DEBIAN.name });
  });

  it('reads the attempt while an install replaces an OS', () => {
    expect(row({ state: 'Reinstalling', current: { installationRef: { name: 'i1' }, image: UBUNTU }, attempt: { installationRef: { name: 'i2' }, image: DEBIAN } }))
      .toEqual({ kind: 'text', text: 'Reinstalling Debian 12' });
    expect(row({ state: 'Installing', current: { installationRef: { name: 'i1' }, image: UBUNTU }, attempt: { installationRef: { name: 'i2' }, image: DEBIAN } }))
      .toEqual({ kind: 'text', text: 'Installing Debian 12' });
  });

  it('reads a first install as not installed yet, so the row does not repeat the banner', () => {
    expect(row({ state: 'Installing', attempt: { installationRef: { name: 'i1' }, image: DEBIAN } })).toEqual({ kind: 'text', text: 'Not installed yet' });
    expect(row({ state: 'Waiting', attempt: { installationRef: { name: 'i1' }, image: DEBIAN } })).toEqual({ kind: 'text', text: 'Not installed yet' });
    expect(row({ state: 'NotInstalled' })).toEqual({ kind: 'text', text: 'Not installed yet' });
  });

  it('reads Unknown, with why, after an outcome that may have changed the disk', () => {
    expect(row({ state: 'Unknown', current: { installationRef: { name: 'i1' }, image: UBUNTU }, lastFailure: { installationRef: { name: 'i2' }, image: DEBIAN, outcome: 'Failed' } }))
      .toEqual({ kind: 'text', text: 'Unknown', tip: 'Install failed. The disk may have changed.' });
    expect(row({ state: 'Unknown' })).toEqual({ kind: 'text', text: 'Unknown', tip: 'The disk may have changed.' });
  });

  it('reads Unknown, as not recorded, without a Machine\'s OS', () => {
    expect(osRow(undefined)).toEqual({ kind: 'text', text: 'Unknown', tip: "The server's OS is not recorded yet." });
  });
});

describe('useHeldMachineOs: the read behind the row', () => {
  const MACHINE = { project: 'project-a', namespace: 'default', name: 'web-01' };
  const machine = { metadata: { name: 'web-01', namespace: 'default' }, spec: {}, status: { operatingSystem: { state: 'Installed', current: { installationRef: { name: 'i1' }, image: DEBIAN } } } };
  const client = () => new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const hook = (queryClient: QueryClient, held: typeof MACHINE | null = MACHINE) =>
    renderHook(() => useHeldMachineOs(held ?? undefined), { wrapper: ({ children }: { children: ReactNode }) => <QueryClientProvider client={queryClient}>{children}</QueryClientProvider> });
  afterEach(() => vi.unstubAllGlobals());

  it('is loading, and the row shows nothing, until the Machine is read', () => {
    vi.stubGlobal('fetch', vi.fn(() => new Promise(() => {})));
    const { result } = hook(client());
    expect(result.current).toEqual({ status: 'loading' });
    expect(osRowOf(result.current)).toEqual({ kind: 'loading' });
  });

  it('reads Unknown, as could not be read, when the fetch is rejected, and never the data from before', async () => {
    const queryClient = client();
    queryClient.setQueryData(heldMachineKey(MACHINE), machine);
    vi.stubGlobal('fetch', vi.fn(async () => Response.json({ error: 'Permission denied' }, { status: 403 })));
    const { result } = hook(queryClient);
    expect(result.current.status).toBe('ok');
    await queryClient.refetchQueries({ queryKey: heldMachineKey(MACHINE) });
    await waitFor(() => expect(result.current).toEqual({ status: 'unreadable' }));
    expect(osRowOf(result.current)).toEqual({ kind: 'text', text: 'Unknown', tip: "The server's OS could not be read." });
  });

  it('reads absent, as not recorded, without a holding Machine or with no OS status on it', async () => {
    expect(hook(client(), null).result.current).toEqual({ status: 'absent' });
    vi.stubGlobal('fetch', vi.fn(async () => Response.json({ data: { ...machine, status: {} } })));
    const { result } = hook(client());
    await waitFor(() => expect(result.current).toEqual({ status: 'absent' }));
    expect(osRowOf(result.current)).toEqual({ kind: 'text', text: 'Unknown', tip: "The server's OS is not recorded yet." });
  });

  it('reads the OS once the Machine is read', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => Response.json({ data: machine })));
    const { result } = hook(client());
    await waitFor(() => expect(result.current.status).toBe('ok'));
    expect(osRowOf(result.current)).toMatchObject({ kind: 'installed', label: 'Debian 12' });
  });
});
