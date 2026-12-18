import { SiteEquipment } from './site-page';
import type { SiteDevice } from '../lib/site-scope';
import type { Device } from '../../../shared/fleet-api';
import { act, fireEvent, render, screen, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { describe, expect, it } from 'vitest';

const gear = (name: string, fn: SiteDevice['fn']): SiteDevice => ({
  fn,
  device: { metadata: { name, namespace: 'default' }, spec: { identity: {} } } as unknown as Device,
  placement: { rack: { name: 'rack9', label: 'rack9' }, position: 3, face: 'front' },
});
const draw = (equipment: SiteDevice[]) => render(<MemoryRouter><SiteEquipment equipment={equipment} base="/plugins/x" several={false} /></MemoryRouter>);
const rows = () => screen.queryAllByTestId('fleet-plugin-site-device').map((row) => row.getAttribute('data-device'));

describe('Other equipment', () => {
  it('opens on the first kind with devices, keeps an empty kind at 0 and disabled, and leaves Unclassified out when none is', () => {
    draw([gear('pdu7', 'power'), gear('panel7', 'passive'), gear('panel8', 'passive')]);
    expect(screen.getByTestId('fleet-plugin-site-tab-power')).toHaveAttribute('aria-selected', 'true');
    expect(rows()).toEqual(['pdu7']);
    expect(screen.getByTestId('fleet-plugin-site-tab-network')).toBeDisabled();
    expect(screen.getByTestId('fleet-plugin-site-tab-network')).toHaveTextContent('Network0');
    expect(screen.getByTestId('fleet-plugin-site-tab-passive')).toHaveTextContent('Passive2');
    expect(screen.queryByTestId('fleet-plugin-site-tab-unclassified')).toBeNull();
    act(() => { fireEvent.mouseDown(screen.getByTestId('fleet-plugin-site-tab-passive'), { button: 0 }); });
    expect(rows()).toEqual(['panel7', 'panel8']);
    // The rows still open the Device in Inventory.
    expect(within(screen.getByTestId('fleet-plugin-site-passive')).getByRole('link', { name: 'Open panel7' })).toHaveAttribute('href', '/plugins/x/inventory?kind=Device&record=panel7&namespace=default');
  });

  it('names its switch and shows Unclassified when a Device has no function', () => {
    draw([gear('mystery1', 'unclassified')]);
    expect(screen.getByRole('tablist', { name: 'Equipment by kind' })).toBeInTheDocument();
    expect(screen.getByTestId('fleet-plugin-site-tab-unclassified')).toHaveAttribute('aria-selected', 'true');
    expect(rows()).toEqual(['mystery1']);
  });
});
