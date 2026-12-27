import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, renderHook, screen, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { CHANGED_SINCE_SEEN, DeleteDialog } from '../components/delete-dialog';
import { HardwareProfiles } from '../components/hardware-profiles';
import { toMachineCapacity, toMachineProfile, type RawMachineCapacity, type RawMachineProfile } from '../types';
import { ApiError, deleteMachineCapacity, deleteMachineProfile, useDeleteMachineCapacity, useDeleteMachineProfile, useMachineCapacities, useMachineProfiles } from './api';

afterEach(() => vi.unstubAllGlobals());

const metadata = { name: 'example', namespace: 'default', uid: 'uid-a', resourceVersion: '7' };
const profile = { metadata, spec: { cpu: { architecture: 'amd64', cores: 8 }, memory: { capacity: '32Gi' } } } as RawMachineProfile;
const capacity = { metadata, spec: { deviceRef: { name: 'example-device' }, allocationPolicy: 'Disabled' } } as RawMachineCapacity;
const options = { apiVersion: 'v1', kind: 'DeleteOptions', preconditions: { uid: 'uid-a', resourceVersion: '7' } };

describe('deletes apply only to the object the page read', () => {
  it.each([
    ['capacity', () => deleteMachineCapacity(toMachineCapacity(capacity)), '/namespaces/default/machinecapacities/example'],
    ['hardware profile', () => deleteMachineProfile(toMachineProfile(profile)), '/machineprofiles/example'],
  ])('sends the uid and version of the %s', async (_, remove, path) => {
    const fetch = vi.fn().mockResolvedValue(Response.json({ data: {} }));
    vi.stubGlobal('fetch', fetch);
    await remove();
    const [url, init] = fetch.mock.calls[0];
    expect(url).toMatch(new RegExp(`${path}$`));
    expect(init).toMatchObject({ method: 'DELETE', headers: { 'Content-Type': 'application/json' } });
    expect(JSON.parse(init.body)).toEqual(options);
  });

  it.each([
    ['no uid', { resourceVersion: '7' }],
    ['an empty uid', { uid: '', resourceVersion: '7' }],
    ['no version', { uid: 'uid-a' }],
    ['an empty version', { uid: 'uid-a', resourceVersion: '' }],
    ['neither', {}],
  ])('sends no delete for a record with %s', async (_, identity) => {
    const fetch = vi.fn();
    vi.stubGlobal('fetch', fetch);
    await expect(deleteMachineCapacity({ name: 'example', namespace: 'default', ...identity })).rejects.toThrow('nothing was deleted');
    await expect(deleteMachineProfile({ name: 'example', ...identity })).rejects.toThrow('nothing was deleted');
    expect(fetch).not.toHaveBeenCalled();
  });

  it.each([
    ['capacity', () => ({ list: useMachineCapacities(), deletion: useDeleteMachineCapacity() }), capacity],
    ['hardware profile', () => ({ list: useMachineProfiles(), deletion: useDeleteMachineProfile() }), profile],
  ])('answers a %s delete without waiting for the list to be read again', async (_, hooks, record) => {
    let reads = 0;
    vi.stubGlobal('fetch', vi.fn((_url: string, init?: RequestInit) => {
      if (init?.method === 'DELETE') return Promise.resolve(Response.json({ data: {} }));
      // The first read answers; the one after the delete never does.
      return ++reads === 1 ? Promise.resolve(Response.json({ data: { items: [record] } })) : new Promise(() => {});
    }));
    const client = new QueryClient();
    const { result } = renderHook(() => hooks(), { wrapper: ({ children }) => <QueryClientProvider client={client}>{children}</QueryClientProvider> });
    await vi.waitFor(() => expect(result.current.list.data).toHaveLength(1));
    await act(() => result.current.deletion.mutateAsync(metadata));
    expect(reads).toBe(2);
    await vi.waitFor(() => expect(result.current.deletion.isPending).toBe(false));
  });

  it('says the record changed only for a delete that names a version', () => {
    const dialog = (onlyAsSeen?: boolean) => (
      <DeleteDialog name="example" resource="offering" onlyAsSeen={onlyAsSeen} pending={false} error={new ApiError(409, 'x')} onConfirm={vi.fn()} onOpenChange={vi.fn()} />
    );
    const { rerender } = render(dialog());
    expect(screen.queryByText(CHANGED_SINCE_SEEN)).toBeNull();
    expect(screen.getByText(/^Conflict \(409\)/)).toBeInTheDocument();
    rerender(dialog(true));
    expect(screen.getByText(CHANGED_SINCE_SEEN)).toBeInTheDocument();
  });

  it('keeps the version the person opened, says the record changed, and reads the list again', async () => {
    let current = profile;
    let deletes = 0;
    let reads = 0;
    vi.stubGlobal('fetch', vi.fn(async (url: string, init?: RequestInit) => {
      if (init?.method === 'DELETE') {
        deletes++;
        expect(JSON.parse(init.body as string)).toEqual(options);
        return Response.json({ error: 'the UID in the precondition does not match' }, { status: 409 });
      }
      if (!url.includes('/machineprofiles')) return Response.json({ data: { items: [] } });
      reads++;
      return Response.json({ data: { items: [current] } });
    }));
    const client = new QueryClient();
    render(<QueryClientProvider client={client}><MemoryRouter><HardwareProfiles show={vi.fn()} /></MemoryRouter></QueryClientProvider>);
    fireEvent.click(await screen.findByRole('button', { name: 'Delete example' }));
    const form = await screen.findByTestId('fleet-plugin-delete-form');
    // Recreated under the same name while the dialog is open, and read by the list's poll.
    current = { ...profile, metadata: { ...metadata, uid: 'uid-b', resourceVersion: '9' } };
    await client.refetchQueries();
    const before = reads;
    fireEvent.change(form.querySelector('input[name="confirm"]') as HTMLInputElement, { target: { value: 'example' } });
    fireEvent.click(screen.getByRole('button', { name: 'Delete' }));
    expect(await within(form).findByText(CHANGED_SINCE_SEEN)).toBeInTheDocument();
    expect(deletes).toBe(1);
    await vi.waitFor(() => expect(reads).toBeGreaterThan(before));
  });
});
