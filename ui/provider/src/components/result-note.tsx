// What a write did, said once on the page after its dialog closes: "Reserved
// srv-01 for Example Org / Alpha." staff-portal does not share its toast
// module with plugins, so a plugin toast would never reach the host's
// Toaster; this inline line is the plugin's own feedback. Failures stay in
// the dialog that made the write, in writeFailure()'s words, except a write
// that succeeded only in part: its line is a failure, with the action that
// finishes it.

import { Button } from '@datum-cloud/datum-ui/button';
import { CircleCheck, TriangleAlert, X } from 'lucide-react';
import { useCallback, useState } from 'react';
import './capacity.css';

export interface Result {
  text: string;
  /** The write succeeded only in part. */
  failure?: boolean;
  /** What finishes it. */
  action?: { label: string; onSelect: () => void };
}

export function useResult(): { result?: Result; show: (text: string, more?: Omit<Result, 'text'>) => void; clear: () => void } {
  const [result, setResult] = useState<Result>();
  const show = useCallback((text: string, more?: Omit<Result, 'text'>) => setResult({ text, ...more }), []);
  const clear = useCallback(() => setResult(undefined), []);
  return { result, show, clear };
}

export function ResultNote({ result, onDismiss }: { result?: Result; onDismiss: () => void }) {
  if (!result) return null;
  return (
    <p className="fleet-result" role="status" data-testid="fleet-plugin-result" data-tone={result.failure ? 'failure' : undefined}>
      {result.failure ? <TriangleAlert size={14} aria-hidden="true" /> : <CircleCheck size={14} aria-hidden="true" />}
      <span>{result.text}</span>
      {result.action && (
        <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link fleet-result-action" data-testid="fleet-plugin-result-action" onClick={result.action.onSelect}>
          {result.action.label}
        </Button>
      )}
      <Button type="secondary" theme="borderless" size="icon" htmlType="button" aria-label="Dismiss" onClick={onDismiss} icon={<X size={14} aria-hidden="true" />} />
    </p>
  );
}
