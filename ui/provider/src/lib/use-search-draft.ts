import { DEFAULT_SEARCH_DEBOUNCE_MS } from '@datum-cloud/datum-ui/hooks';
import { useCallback, useEffect, useRef, useState } from 'react';

/** Search applies this long after the last keystroke: datum-ui's search delay. */
export const SEARCH_DELAY_MS = DEFAULT_SEARCH_DEBOUNCE_MS;

/**
 * A search box's text, kept locally while the reader types and applied after
 * a pause.
 *
 * Bind the input to `draft` and `change`, not to the applied value. In
 * staff-portal a search-param change is a navigation that waits on the host's
 * loaders before the address changes, so an input that reads the address
 * drops keystrokes while the navigation is pending, and an input that
 * navigates on every keystroke sends a host request for each one.
 *
 * `applied` is the value in effect, usually read from the address. A change
 * to it that this hook did not make, such as Clear filters, replaces the draft
 * and cancels a pending apply. When the address catches up with a value this
 * hook applied, the draft is left alone, so characters typed while the
 * navigation was pending stay. datum-ui's `useDebouncedSearchInput` copies
 * every change of the external value into the draft, which would erase those
 * characters, so it is not used here.
 *
 * `flush` applies the draft at once, for Enter.
 */
export function useSearchDraft(applied: string, apply: (value: string) => void, delay: number = SEARCH_DELAY_MS) {
  const [draft, setDraft] = useState(applied);
  const current = useRef(draft);
  current.current = draft;
  const last = useRef(applied);
  const timer = useRef<ReturnType<typeof setTimeout>>(undefined);
  const latest = useRef(apply);
  latest.current = apply;

  useEffect(() => {
    if (applied === last.current) return;
    clearTimeout(timer.current);
    last.current = applied;
    setDraft(applied);
  }, [applied]);
  useEffect(() => () => clearTimeout(timer.current), []);

  const commit = useCallback((value: string) => {
    clearTimeout(timer.current);
    if (value === last.current) return;
    last.current = value;
    latest.current(value);
  }, []);
  const change = useCallback((value: string) => {
    setDraft(value);
    clearTimeout(timer.current);
    timer.current = setTimeout(() => commit(value), delay);
  }, [commit, delay]);
  const flush = useCallback(() => commit(current.current), [commit]);

  return { draft, change, flush };
}
