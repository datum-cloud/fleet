// A command to run, with Copy. In-portal actions that aren't offered yet show
// the exact datumctl command here instead.

import { CopyButton } from './copy-button';

export function CommandSnippet({ command, note, label }: { command: string; note?: string; label?: string }) {
  return (
    <div className="flex min-w-0 flex-col gap-1" data-testid="fleet-command">
      {label && <span className="text-muted-foreground text-xs">{label}</span>}
      <span className="fleet-command">
        <code className="min-w-0 font-mono text-xs wrap-anywhere select-all sm:text-sm">{command}</code>
        <CopyButton value={command} className="bg-card" />
      </span>
      {note && <span className="text-muted-foreground text-xs">{note}</span>}
    </div>
  );
}
