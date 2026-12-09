// A table frame marks itself while its table has columns off screen to the
// right (data-scroll-more), and its CSS fades that edge into the card colour.
// Nothing is drawn while nothing scrolls, or once the last column is in view.

import { useEffect, useLayoutEffect, useRef, type HTMLAttributes, type RefObject } from 'react';
import './capacity.css';

const SCROLLER = '[data-slot="table-container"]';

/** Sets or clears the frame's mark from its table container's scroll position. */
export function markScrollEdge(frame: HTMLElement | null): void {
  if (!frame) return;
  const scroller = frame.querySelector<HTMLElement>(SCROLLER);
  const more = !!scroller && scroller.scrollLeft + scroller.clientWidth < scroller.scrollWidth - 1;
  if (frame.hasAttribute('data-scroll-more') !== more) frame.toggleAttribute('data-scroll-more', more);
}

/** Keeps the frame's mark current as its table scrolls, resizes or re-renders. */
export function useScrollFade(frame: RefObject<HTMLElement | null>): void {
  // Rows change with every render of the table's owner.
  useLayoutEffect(() => markScrollEdge(frame.current));
  useEffect(() => {
    const element = frame.current;
    if (!element) return;
    const update = () => markScrollEdge(element);
    // Scroll does not bubble; capture it from the container inside the frame.
    element.addEventListener('scroll', update, true);
    const resize = typeof ResizeObserver === 'undefined' ? undefined : new ResizeObserver(update);
    // The table may appear later or be swapped (loading, empty, rows): observe whichever is there now.
    let table: Element | null = null;
    const watch = () => {
      const current = element.querySelector(`${SCROLLER} > table`);
      if (current !== table) {
        if (table) resize?.unobserve(table);
        if (current) resize?.observe(current);
        table = current;
      }
      update();
    };
    resize?.observe(element);
    watch();
    const mutations = typeof MutationObserver === 'undefined' ? undefined : new MutationObserver(watch);
    mutations?.observe(element, { childList: true, subtree: true });
    return () => {
      element.removeEventListener('scroll', update, true);
      resize?.disconnect();
      mutations?.disconnect();
    };
  }, [frame]);
}

/** A table's frame that keeps its scroll mark current. */
export function ScrollFrame(props: HTMLAttributes<HTMLDivElement> & { 'data-testid'?: string }) {
  const frame = useRef<HTMLDivElement>(null);
  useScrollFade(frame);
  return <div ref={frame} {...props} />;
}
