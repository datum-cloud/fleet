import { act, fireEvent, render, screen, within } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { MemoryRouter } from 'react-router';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { PhysicalInventory } from './physical-inventory';
import { SEARCH_DELAY_MS } from '../lib/use-search-draft';
import { categoryMenu, categoryNavigation, categoryTrigger, chooseCategory } from '../test/inventory-category';
import { openFilters } from '../test/field-select';
import { toInventory } from '../inventory';
import { fixturePhysicalClaims, fixturePhysicalDevices, fixturePhysicalRecords } from '../lib/fixtures';

const inventory = toInventory(fixturePhysicalClaims, fixturePhysicalDevices, fixturePhysicalRecords);

function browse(query = '', data = inventory) {
  return render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><MemoryRouter initialEntries={[`/inventory${query}`]}><PhysicalInventory inventory={data} /></MemoryRouter></QueryClientProvider>);
}

describe('hardware directory', () => {
  it('uses Datum inputs, the category switcher and the datum-ui data table', () => {
    browse();
    expect(screen.getByRole('searchbox', { name: 'Search devices' })).toHaveAttribute('data-slot', 'input');
    const navigation = categoryNavigation();
    expect(categoryTrigger(navigation)).toHaveAccessibleName('Inventory category: Devices');
    expect(within(categoryMenu(navigation)).getByRole('link', { name: 'Devices' })).toHaveAttribute('aria-current', 'page');
    const table = screen.getByRole('table', { name: 'Devices' });
    expect(within(table).getByRole('button', { name: /^Sort by Name/ })).toBeInTheDocument();
    chooseCategory('Facilities', navigation);
    expect(screen.getByRole('searchbox', { name: 'Search facilities' })).toHaveValue('');
  });

  it('uses the Datum card access state while keeping retry and region semantics', () => {
    browse('', { ...inventory, issues: { Device: { status: 403 }, Site: { status: 403 }, Facility: { status: 403 }, Rack: { status: 403 }, DeviceClaim: { status: 403 }, Cable: { status: 403 }, PowerFeed: { status: 403 }, Manufacturer: { status: 403 }, DeviceType: { status: 403 } } });
    expect(screen.getByRole('region', { name: 'Inventory access needed' })).toHaveAttribute('data-slot', 'card');
    expect(screen.queryByRole('button', { name: 'Try again' })).not.toBeInTheDocument();
  });

  it.each(inventory.physical)('renders $kind details without creation metadata', record => {
    const data = structuredClone(inventory);
    for (const item of data.physical) delete item.metadata.creationTimestamp;
    browse(`?kind=${record.kind}&record=${record.metadata.name}&namespace=${record.metadata.namespace}`, data);
    expect(within(screen.getByRole('region', { name: 'Record' })).getByText(record.metadata.name)).toBeInTheDocument();
    expect(screen.queryByRole('tab', { name: /History/ })).not.toBeInTheDocument();
    expect(screen.queryByText(/Unexpected Application Error/)).not.toBeInTheDocument();
  });
  it('does not turn no-read permission into empty inventory or zero counts', () => {
    browse('', { ...inventory, issues: { Manufacturer: { status: 403 }, DeviceType: { status: 403 }, Site: { status: 403 }, Device: { status: 403 }, DeviceClaim: { status: 403 }, Facility: { status: 403 }, Rack: { status: 403 }, Cable: { status: 403 }, PowerFeed: { status: 403 } } });
    expect(screen.getByRole('heading', { name: 'Inventory access needed' })).toBeInTheDocument();
    expect(screen.queryByText('No devices recorded')).not.toBeInTheDocument();
    expect(screen.queryByText('Example compute server')).not.toBeInTheDocument();
    expect(screen.queryByRole('link', { name: /Devices 0/ })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /retry|try again/i })).not.toBeInTheDocument();
  });

  it('preserves permitted facilities and handles a denied device deep link without echoing identity', () => {
    browse('?kind=Device&record=private-device&namespace=private', { ...inventory, issues: { Device: { status: 403 } } });
    expect(screen.getByText('Inventory access needed')).toBeInTheDocument();
    expect(screen.queryByText(/private-device/)).not.toBeInTheDocument();
    expect(categoryTrigger()).toHaveAccessibleName('Inventory category: Devices');
    chooseCategory('Facilities');
    expect(screen.getByRole('link', { name: 'Example facility' })).toBeInTheDocument();
  });

  it('removes previously visible identities when a permission result changes', () => {
    const client = new QueryClient();
    const view = (data: typeof inventory) => <QueryClientProvider client={client}><MemoryRouter initialEntries={['/inventory?kind=Device&record=rack-01-u12-synthetic-0001&namespace=default']}><PhysicalInventory inventory={data} /></MemoryRouter></QueryClientProvider>;
    const result = render(view(inventory));
    expect(screen.getByText('SYNTHETIC-0001')).toBeInTheDocument();
    result.rerender(view({ ...inventory, issues: { Device: { status: 403 } } }));
    expect(screen.queryByText('SYNTHETIC-0001')).not.toBeInTheDocument();
    expect(screen.queryByText('Example compute server')).not.toBeInTheDocument();
    expect(screen.getByText('Inventory access needed')).toBeInTheDocument();
  });

  it.each([[404, 'Inventory section unavailable'], [503, 'Inventory is temporarily unavailable']])('distinguishes collection failure %s', (status, title) => {
    browse('?kind=Device', { ...inventory, issues: { Device: { status: Number(status) } } });
    expect(screen.getByRole('heading', { name: String(title) })).toBeInTheDocument();
    expect(screen.queryByText('No devices recorded')).not.toBeInTheDocument();
  });

  it('offers physical kinds, Sites and Hardware models without writes or a report upload', () => {
    const { container } = browse();
    const menu = within(categoryMenu());
    for (const name of ['Devices', 'Cables', 'Power feeds', 'Sites', 'Facilities', 'Racks', 'Planned slots', 'Manufacturers', 'Device types']) expect(menu.getByRole('link', { name })).toBeInTheDocument();
    fireEvent.keyDown(document.activeElement ?? document.body, { key: 'Escape' });
    expect(screen.getByRole('button', { name: /create/i })).toBeDisabled();
    expect(screen.queryByRole('button', { name: /edit|delete|apply(?! search)|sync|import/i })).not.toBeInTheDocument();
    expect(container.querySelector('input[type="file"]')).toBeNull();
    expect(screen.queryByText(/GitOps|Flux/)).not.toBeInTheDocument();
  });

  it('clears location and model filters from the no-match view, and offers Clear filters only when one is set', () => {
    const facility = fixturePhysicalRecords.find(record => record.kind === 'Facility')!;
    browse(`?kind=Device&location=${facility.metadata.namespace}/${facility.metadata.name}&model=no-such-model`);
    expect(screen.getByText('No matching records')).toBeInTheDocument();
    // One in the Filter popover, one in the empty view.
    openFilters();
    expect(screen.getAllByRole('button', { name: 'Clear filters' })).toHaveLength(2);
    fireEvent.click(within(screen.getByTestId('fleet-plugin-inventory-empty')).getByRole('button', { name: 'Clear filters' }));
    expect(screen.getByRole('link', { name: 'Example compute server' })).toBeInTheDocument();
    expect(screen.getByLabelText('Filter by facility')).toHaveValue('');
    // Only the popover's Clear filters remains, disabled until a filter is set.
    expect(screen.getByRole('button', { name: 'Clear filters' })).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Filter' })).toBeInTheDocument();
  });

  it('drops search text not yet applied when Clear filters runs before the pause', async () => {
    const facility = fixturePhysicalRecords.find(record => record.kind === 'Facility')!;
    browse(`?kind=Device&location=${facility.metadata.namespace}/${facility.metadata.name}&model=no-such-model`);
    fireEvent.change(screen.getByRole('searchbox', { name: 'Search devices' }), { target: { value: 'no-such-serial' } });
    fireEvent.click(within(screen.getByTestId('fleet-plugin-inventory-empty')).getByRole('button', { name: 'Clear filters' }));
    expect(screen.getByRole('searchbox', { name: 'Search devices' })).toHaveValue('');
    // The keystroke typed before Clear does not come back after the pause.
    await act(() => new Promise(resolve => setTimeout(resolve, SEARCH_DELAY_MS + 50)));
    expect(screen.getByRole('searchbox', { name: 'Search devices' })).toHaveValue('');
    expect(screen.getByRole('link', { name: 'Example compute server' })).toBeInTheDocument();
  });

  it('searches identity and resets the filter when navigating categories', () => {
    browse();
    fireEvent.change(screen.getByRole('searchbox'), { target: { value: 'EXAMPLE-001' } });
    fireEvent.submit(screen.getByRole('search'));
    expect(screen.getByRole('link', { name: 'Example compute server' })).toBeInTheDocument();
    expect(screen.queryByRole('link', { name: 'orphan-synthetic-0009' })).not.toBeInTheDocument();
    fireEvent.change(screen.getByRole('searchbox'), { target: { value: 'no-such-serial' } });
    fireEvent.submit(screen.getByRole('search'));
    expect(screen.getByText('No matching records')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Clear filters' }));
    expect(screen.getByRole('link', { name: 'Example compute server' })).toBeInTheDocument();
    chooseCategory('Facilities');
    expect(screen.getByRole('searchbox')).toHaveValue('');
    expect(screen.getByRole('link', { name: 'Example facility' })).toBeInTheDocument();
  });

  it('drills from facility through rack to hardware without claiming free units', () => {
    browse('?kind=Facility&record=example-facility&namespace=default');
    fireEvent.click(screen.getByRole('link', { name: 'Rack 01' }));
    expect(screen.queryByText(/free (units|space)(?! )|units? (are )?(free|available)/i)).toBeNull();
    fireEvent.click(within(screen.getByRole('tablist', { name: 'Rack views' })).getByRole('tab', { name: /^Devices/ }));
    fireEvent.click(within(screen.getByRole('table', { name: 'Rack equipment' })).getByRole('link', { name: 'Example compute server' }));
    expect(screen.getByText('SYNTHETIC-0001')).toBeInTheDocument();
    // A server opens on the Server page; its components are on Hardware & cabling.
    fireEvent.click(screen.getByRole('tab', { name: 'Hardware & cabling' }));
    // The component table is always under the picture: no toggle.
    const rows = within(screen.getByRole('table', { name: 'Components and Cables' })).getAllByRole('row').slice(1);
    expect(rows.map(row => within(row).getAllByRole('cell')[1].textContent)).toEqual(['Power inlet IEC C14', 'Network SFP28']);
    expect(within(rows[0]).getByRole('link', { name: 'Server power cable' })).toBeInTheDocument();
  });

  it('follows typed cable endpoints to the supply without claiming free outlets or available power', () => {
    browse('?kind=Cable&record=power-01&namespace=default');
    expect(document.querySelector('.inventory-cable-line')).toHaveTextContent(/· psu-1$/);
    expect(screen.queryByText(/Cable records, not live link state/)).toBeNull();
    fireEvent.click(screen.getByRole('link', { name: 'Feed A' }));
    expect(screen.getByRole('heading', { name: /^Power outlets?\b/ })).toBeInTheDocument();
    expect(screen.queryByText(/supply ratings do not establish available power/)).toBeNull();
    expect(document.body).not.toHaveTextContent(/\b(free|available) (outlets?|power)\b|outlets? (are )?(free|available)/i);
    // One upstream source sits in the path's Upstream stage, with no tab of its own.
    expect(screen.queryByRole('tab', { name: /^Upstream sources/ })).toBeNull();
    expect(screen.getByRole('list', { name: /Power path/ }).querySelector('[data-stage="upstream"]')).toHaveTextContent('example-provider/Supply/synthetic-supply-a');
  });

  it('retains replacements without choosing an active registration', () => {
    const original = fixturePhysicalDevices[0];
    const replacement = { ...original, metadata: { ...original.metadata, name: 'replacement' }, spec: { ...original.spec, displayName: 'Replacement server' } };
    browse('?kind=DeviceClaim&record=rack-01-u12&namespace=default', toInventory(fixturePhysicalClaims, [original, replacement]));
    expect(screen.getByText(/the active device and its placement are unknown/)).toBeInTheDocument();
    expect(screen.getByRole('link', { name: 'Example compute server' })).toBeInTheDocument();
    expect(screen.getByRole('link', { name: 'Replacement server' })).toBeInTheDocument();
  });

  it('does not resolve relationships across namespaces or infer typed refs from names', () => {
    const foreignRack = { ...fixturePhysicalRecords[1], metadata: { name: 'rack-01', namespace: 'other' } };
    browse('?kind=DeviceClaim&record=rack-01-u12&namespace=default', toInventory(fixturePhysicalClaims, [], [foreignRack]));
    expect(screen.getByText('(record not found)')).toBeInTheDocument();
    expect(screen.queryByRole('link', { name: 'Rack 01' })).not.toBeInTheDocument();
  });

  it('handles category emptiness and deleted deep links explicitly', () => {
    const result = browse('?kind=Rack', toInventory([], []));
    expect(screen.getByText('No racks recorded')).toBeInTheDocument();
    result.unmount();
    browse('?kind=Device&record=missing&namespace=default');
    expect(screen.getByRole('heading', { name: 'Record not found' })).toBeInTheDocument();
  });

  it('excludes same-named assets in other namespaces from the directory', () => {
    const original = fixturePhysicalDevices[0];
    const other = { ...original, metadata: { ...original.metadata, namespace: 'other' }, spec: { ...original.spec, displayName: 'Other namespace server', identity: { ...original.spec.identity, serial: 'OTHER-SYNTHETIC-001' } } };
    browse('?kind=Device', toInventory(fixturePhysicalClaims, [original, other]));
    expect(screen.queryByRole('link', { name: 'Other namespace server' })).not.toBeInTheDocument();
    expect(screen.queryByText('OTHER-SYNTHETIC-001')).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('link', { name: 'Example compute server' }));
    expect(screen.getByText('SYNTHETIC-0001')).toBeInTheDocument();
  });

  it('shows the explicit no-hardware-identity marker instead of a missing serial', () => {
    const original = fixturePhysicalDevices[0];
    const panel = { ...original, metadata: { ...original.metadata, name: 'synthetic-patch-panel' }, spec: { ...original.spec, displayName: 'Synthetic patch panel', bmc: undefined, identity: { model: 'Example 24-port panel', unidentified: true, unidentifiedReason: 'passive panel; no serial on the chassis' } } };
    browse('?kind=Device', toInventory(fixturePhysicalClaims, [panel]));
    expect(screen.getByRole('cell', { name: 'None' }).querySelector('[title]')).toHaveAttribute('title', 'passive panel; no serial on the chassis');
    fireEvent.click(screen.getByRole('link', { name: 'Synthetic patch panel' }));
    expect(screen.getByText(/passive panel; no serial on the chassis · cannot be sold/)).toBeInTheDocument();
  });

});
