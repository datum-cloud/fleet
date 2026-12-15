import { markScrollEdge, ScrollFrame } from './scroll-fade';
import { act, fireEvent, render, screen } from '@testing-library/react';
import { useState } from 'react';
import { describe, expect, it } from 'vitest';

/** A table container measured as a browser would lay it out. */
function measure(scroller: HTMLElement, { scrollWidth, clientWidth, scrollLeft = 0 }: { scrollWidth: number; clientWidth: number; scrollLeft?: number }) {
  Object.defineProperty(scroller, 'scrollWidth', { configurable: true, value: scrollWidth });
  Object.defineProperty(scroller, 'clientWidth', { configurable: true, value: clientWidth });
  Object.defineProperty(scroller, 'scrollLeft', { configurable: true, writable: true, value: scrollLeft });
}

describe('table scroll fade', () => {
  it('marks the frame only while columns are off screen to the right', () => {
    render(<ScrollFrame className="fleet-table" data-testid="frame"><div data-slot="table-container"><table><tbody><tr><td>row</td></tr></tbody></table></div></ScrollFrame>);
    const frame = screen.getByTestId('frame');
    const scroller = frame.querySelector<HTMLElement>('[data-slot="table-container"]')!;
    // Nothing scrolls: no fade.
    expect(frame).not.toHaveAttribute('data-scroll-more');
    measure(scroller, { scrollWidth: 800, clientWidth: 390 });
    fireEvent.scroll(scroller);
    expect(frame).toHaveAttribute('data-scroll-more');
    // Scrolled to the end: gone again.
    measure(scroller, { scrollWidth: 800, clientWidth: 390, scrollLeft: 410 });
    fireEvent.scroll(scroller);
    expect(frame).not.toHaveAttribute('data-scroll-more');
    measure(scroller, { scrollWidth: 390, clientWidth: 390 });
    markScrollEdge(frame);
    expect(frame).not.toHaveAttribute('data-scroll-more');
  });

  it('measures a table that appears after the frame mounts, as when rows replace a loading state', async () => {
    let show: () => void = () => {};
    function Later() {
      const [rows, setRows] = useState(false);
      show = () => setRows(true);
      return <div data-slot="table-container" data-testid="scroller">{rows ? <table><tbody><tr><td>row</td></tr></tbody></table> : <p>Loading</p>}</div>;
    }
    // The frame's owner does not re-render: only its child does, so only the frame's observer can see the table arrive.
    render(<ScrollFrame className="fleet-table" data-testid="frame"><Later /></ScrollFrame>);
    const frame = screen.getByTestId('frame');
    measure(screen.getByTestId('scroller'), { scrollWidth: 800, clientWidth: 390 });
    expect(frame).not.toHaveAttribute('data-scroll-more');
    await act(async () => show());
    expect(frame).toHaveAttribute('data-scroll-more');
  });
});
