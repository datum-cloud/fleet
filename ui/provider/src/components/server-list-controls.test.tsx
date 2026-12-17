import { act, fireEvent, render, screen, within } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import { FacetFields } from './server-list-controls';
import type { FacetOption } from '../lib/server-facets';

const option = (key: string, count: number, selected = false): FacetOption => ({ key, label: key, count, selected });

describe('FacetFields', () => {
  it('gives each facet with options one labelled multi-select whose options carry their counts', () => {
    const onChoose = vi.fn();
    render(<FacetFields facets={[
      { facet: 'stage', options: [option('reachable', 2, true), option('offered', 1234)] },
      { facet: 'health', options: [option('ok', 5)] },
      { facet: 'reason', options: [] },
    ]} onChoose={onChoose} />);
    expect(screen.getAllByRole('button').flatMap((b) => (b.dataset.facet ? [b.getAttribute('aria-label')] : []))).toEqual(['Filter by stage', 'Filter by health']);
    const stage = screen.getByRole('button', { name: 'Filter by stage' });
    expect(within(stage).getByRole('button', { name: 'Remove reachable (2)' })).toBeInTheDocument();
    act(() => fireEvent.click(stage));
    expect(screen.getAllByRole('option').map((o) => o.textContent)).toEqual(['reachable (2)', 'offered (1,234)']);
    // A second option adds to the first: options of one facet are OR'd.
    act(() => fireEvent.click(screen.getAllByRole('option').find((o) => o.dataset.value === 'offered')!));
    expect(onChoose).toHaveBeenLastCalledWith('stage', ['reachable', 'offered']);
  });
});
