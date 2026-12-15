import { fireEvent, render, screen, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { describe, expect, it } from 'vitest';
import { freshDetail, StatePopover } from './state-popover';

describe('freshDetail', () => {
  it('drops a raw line that only repeats the label or the reason', () => {
    const reason = 'Fleet cannot show that nothing ran on the server while it was bound.';
    expect(freshDetail([`ReleaseUnproven: ${reason}`], 'Release unproven', reason)).toEqual([]);
    expect(freshDetail(['Ready False · ReleaseUnproven'], 'Release unproven', reason)).toEqual(['Ready False · ReleaseUnproven']);
    expect(freshDetail([`Ready False · ReleaseUnproven: ${reason}`], 'Release unproven', reason)).toEqual(['Ready False · ReleaseUnproven']);
    expect(freshDetail(undefined, 'x', 'y')).toEqual([]);
  });
});

describe('StatePopover', () => {
  it('folds the raw conditions behind a closed Details disclosure that opens on demand', async () => {
    render(<MemoryRouter><StatePopover label="Unhealthy" reason="Fleet has no current hardware read." detail={['Healthy False (DiscoveryNotCurrent)']} testId="state" /></MemoryRouter>);
    fireEvent.click(screen.getByTestId('state'));
    const popover = await screen.findByTestId('state-popover');
    const details = popover.querySelector('details')!;
    expect(details).not.toHaveAttribute('open');
    expect(within(popover).getByText('Details').tagName).toBe('SUMMARY');
    fireEvent.click(within(popover).getByText('Details'));
    details.open = true;
    expect(within(popover).getByRole('list', { name: 'As Fleet reports it' })).toHaveTextContent('Healthy False (DiscoveryNotCurrent)');
  });

  it('shows no Details when every raw line repeats what is said', async () => {
    render(<MemoryRouter><StatePopover label="Release unproven" reason="It was not proven." detail={['ReleaseUnproven: It was not proven.']} testId="state" /></MemoryRouter>);
    fireEvent.click(screen.getByTestId('state'));
    expect((await screen.findByTestId('state-popover')).querySelector('details')).toBeNull();
  });

  it('marks a warning after the label without changing the label', () => {
    render(<MemoryRouter><StatePopover label="In use" badge="muted" warning reason="Used by web-01; its hardware read is old." testId="state" /></MemoryRouter>);
    expect(screen.getByTestId('state')).toHaveTextContent(/^In use$/);
    expect(screen.getByTestId('state-warning')).toBeInTheDocument();
  });
});
