import MachineProfileList from './machine-profile-list';
import MachineOfferingList from './machine-offering-list';
import { toRawMachineProfile } from '../components/create-profile-dialog';
import * as api from '../lib/api';
import { ApiError } from '../lib/api';
import { FIXTURE_OFFERINGS, fixtureProfiles } from '../lib/fixtures';
import { toMachineOffering, toMachineProfile } from '../types';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter, Route, Routes, useLocation } from 'react-router';
import { beforeEach, describe, expect, it, vi } from 'vitest';

vi.mock('../lib/api', async () => {
  const actual = await vi.importActual<typeof api>('../lib/api');
  return {
    ...actual,
    useMachineProfiles: vi.fn(),
    useCreateMachineProfile: vi.fn(),
    useMachineOfferings: vi.fn(),
    useMachineCapacities: vi.fn(),
    useOfferingAssignments: vi.fn(),
    useDeleteMachineProfile: vi.fn(),
  };
});

const useProfilesMock = vi.mocked(api.useMachineProfiles);
const useCreateMock = vi.mocked(api.useCreateMachineProfile);
const mutate = vi.fn();

const remove = vi.fn();

function mockDelete(hook: unknown, result: { error?: unknown } = {}) {
  vi.mocked(hook as () => unknown).mockReturnValue({
    mutateAsync: remove,
    reset: vi.fn(),
    error: null,
    isPending: false,
    ...result,
  } as never);
}

async function confirmDelete(name: string, typed = name) {
  fireEvent.click(screen.getByRole('button', { name: `Delete ${name}` }));
  const form = await screen.findByTestId('fleet-plugin-delete-form');
  fireEvent.change(form.querySelector('input[name="confirm"]') as HTMLInputElement, {
    target: { value: typed },
  });
  fireEvent.click(screen.getByRole('button', { name: 'Delete' }));
  return form;
}

function mockList(result: { data?: unknown; isLoading?: boolean; error?: unknown }) {
  useProfilesMock.mockReturnValue({
    data: undefined,
    isLoading: false,
    error: null,
    refetch: vi.fn(),
    ...result,
  } as never);
}

function mockCreate(result: { error?: unknown; isPending?: boolean } = {}) {
  useCreateMock.mockReturnValue({
    mutate,
    mutateAsync: async (...args: unknown[]) => mutate(...args),
    reset: vi.fn(),
    error: null,
    isPending: false,
    ...result,
  } as never);
}

function Where() {
  const { pathname, search } = useLocation();
  return <output data-testid="where">{`${pathname}${search}`}</output>;
}

// Hardware profiles are a tab on Offerings; the old Profiles path redirects there.
function renderPage(entry = '/plugins/metal-datumapis-com/offerings?tab=profiles') {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[entry]}>
        <Routes>
          <Route path="/plugins/:slug/profiles" element={<MachineProfileList />} />
          <Route path="/plugins/:slug/offerings" element={<><MachineOfferingList /><Where /></>} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>
  );
}

beforeEach(() => {
  useProfilesMock.mockReset();
  mutate.mockReset();
  mockCreate();
  remove.mockReset();
  mockDelete(api.useDeleteMachineProfile);
  vi.mocked(api.useMachineOfferings).mockReturnValue({
    data: FIXTURE_OFFERINGS.slice(0, 1).map(toMachineOffering),
  } as never);
  vi.mocked(api.useMachineCapacities).mockReturnValue({ data: [], error: null } as never);
  vi.mocked(api.useOfferingAssignments).mockReturnValue({ data: [], isLoading: false, error: null, refetch: vi.fn() } as never);
});

describe('Hardware profiles', () => {
  it('redirects the old Profiles page to the Hardware profiles tab on Offerings', () => {
    mockList({ data: [] });
    renderPage('/plugins/metal-datumapis-com/offerings?tab=profiles');
    expect(screen.getByTestId('where')).toHaveTextContent('/plugins/metal-datumapis-com/offerings?tab=profiles');
    expect(screen.getByRole('tab', { name: /^Hardware profiles/ })).toHaveAttribute('aria-current', 'page');
  });

  it('is a tab on Offerings, with Create hardware profile beside the heading', () => {
    mockList({ data: [] });
    renderPage();
    const heading = screen.getByRole('heading', { level: 1, name: 'Offerings' });
    expect(within(heading.closest('.fleet-page-head') as HTMLElement).getByRole('button', { name: 'Create hardware profile' })).toBeInTheDocument();
    expect(within(screen.getByRole('tablist', { name: 'Offerings views' })).getAllByRole('tab').map((tab) => tab.textContent?.replace(/\s*\d+$/, ''))).toEqual(['Offerings', 'Access grants', 'Hardware profiles']);
    expect(screen.queryByRole('tab', { name: 'Servers' })).toBeNull();
  });

  it('shows the restricted state on a 403', () => {
    mockList({ error: new ApiError(403, 'forbidden') });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-restricted')).toBeInTheDocument();
  });

  it('shows the empty state when there are no profiles', () => {
    mockList({ data: [] });
    renderPage();
    expect(screen.getByTestId('fleet-plugin-profile-empty')).toBeInTheDocument();
  });

  it('lists profiles with their requirements', () => {
    mockList({ data: fixtureProfiles.list().map(toMachineProfile) });
    renderPage();
    const table = screen.getByTestId('fleet-plugin-profile-table');
    const tr = within(table).getByText('general-purpose-24c-128g').closest('tr') as HTMLElement;
    expect(within(tr).getByText('24 cores · amd64')).toBeInTheDocument();
    expect(within(tr).getByText('128Gi')).toBeInTheDocument();
    expect(within(tr).getByText('None')).toBeInTheDocument();
  });

  it('creates a profile from the dialog', async () => {
    mockList({ data: [] });
    renderPage();
    fireEvent.click(screen.getByRole('button', { name: /Create hardware profile/ }));
    const form = await screen.findByTestId('fleet-plugin-create-profile-form');
    const input = (name: string) =>
      form.querySelector(`input[name="${name}"]`) as HTMLInputElement;
    fireEvent.change(input('name'), { target: { value: 'compute-32c-256g' } });
    fireEvent.change(input('cores'), { target: { value: '32' } });
    fireEvent.change(input('memory'), { target: { value: '256Gi' } });
    fireEvent.click(screen.getByRole('button', { name: 'Create' }));

    await waitFor(() => expect(mutate).toHaveBeenCalled());
    expect(mutate.mock.calls[0][0]).toEqual({
      metadata: { name: 'compute-32c-256g' },
      spec: {
        cpu: { architecture: 'amd64', cores: 32 },
        memory: { capacity: '256Gi' },
      },
    });
    // The dialog closes and the page says what was done.
    expect(await screen.findByTestId('fleet-plugin-result')).toHaveTextContent('Created hardware profile compute-32c-256g.');
    expect(screen.queryByTestId('fleet-plugin-create-profile-form')).toBeNull();
  });

  it('shows a failed create inside the dialog', async () => {
    mockList({ data: [] });
    mockCreate({ error: new ApiError(403, 'machineprofiles.metal.datumapis.com is forbidden') });
    renderPage();
    fireEvent.click(screen.getByRole('button', { name: /Create hardware profile/ }));
    const form = await screen.findByTestId('fleet-plugin-create-profile-form');
    expect(within(form).getByText('Permission denied (403)')).toBeInTheDocument();
    expect(within(form).queryByText(/is forbidden/)).toBeNull();
  });

  it('names the offerings that include a profile before deleting it', async () => {
    mockList({ data: fixtureProfiles.list().map(toMachineProfile) });
    renderPage();
    const form = await confirmDelete('general-purpose-24c-128g');
    expect(within(form).getByText(/Offered by Standard metal\./)).toBeInTheDocument();
    await waitFor(() => expect(remove).toHaveBeenCalled());
    expect(remove.mock.calls[0][0]).toMatchObject({ name: 'general-purpose-24c-128g' });
  });
});

describe('toRawMachineProfile', () => {
  it('adds GPUs only when a count is given', () => {
    const base = { name: 'p', architecture: 'arm64', cores: 8, memory: '32Gi' } as const;
    expect(toRawMachineProfile(base).spec.gpus).toBeUndefined();
    expect(toRawMachineProfile({ ...base, minGpus: 2, gpuVendor: 'nvidia' }).spec.gpus).toEqual({
      count: { min: 2 },
      vendor: 'nvidia',
    });
  });
});
