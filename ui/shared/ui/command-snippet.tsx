// A command to run, with Copy, such as the ssh command of a login.

import { CopyButton } from './copy-button';

export function CommandSnippet({ command, note }: { command: string; note?: string }) {
  return (
    <div className="flex min-w-0 flex-col gap-1" data-testid="fleet-command">
      <span className="fleet-command">
        <code className="min-w-0 font-mono text-xs wrap-anywhere select-all sm:text-sm">{command}</code>
        <CopyButton value={command} className="bg-card" />
      </span>
      {note && <span className="text-muted-foreground text-xs">{note}</span>}
    </div>
  );
}
