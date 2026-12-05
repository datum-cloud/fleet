// What a write did, said once on the page after its dialog closes: "Reserved
// srv-01 for Example Org / Alpha." staff-portal does not share its toast
// module with plugins, so a plugin toast would never reach the host's
// Toaster; this inline line is the plugin's own feedback. Failures stay in
// the dialog that made the write, in writeFailure()'s words.

import { Button } from '@datum-cloud/datum-ui/button';
import { CircleCheck, X } from 'lucide-react';
import { useCallback, useState } from 'react';
import './capacity.css';

export interface Result {
  text: string;
}

export function useResult(): { result?: Result; show: (text: string) => void; clear: () => void } {
  const [result, setResult] = useState<Result>();
  const show = useCallback((text: string) => setResult({ text }), []);
  const clear = useCallback(() => setResult(undefined), []);
  return { result, show, clear };
}

export function ResultNote({ result, onDismiss }: { result?: Result; onDismiss: () => void }) {
  if (!result) return null;
  return (
    <p className="fleet-result" role="status" data-testid="fleet-plugin-result">
      <CircleCheck size={14} aria-hidden="true" />
      <span>{result.text}</span>
      <Button type="secondary" theme="borderless" size="icon" htmlType="button" aria-label="Dismiss" onClick={onDismiss} icon={<X size={14} aria-hidden="true" />} />
    </p>
  );
}
