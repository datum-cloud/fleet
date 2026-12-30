// A command to run, with Copy. In-portal actions that aren't offered yet show
// the exact datumctl command here instead.

import { COMMAND_WORDS } from '../wording';
import { Button } from '@datum-cloud/datum-ui/button';
import { useCopyToClipboard } from '@datum-cloud/datum-ui/hooks';
import { Icon } from '@datum-cloud/datum-ui/icons';
import { CheckIcon, CopyIcon } from 'lucide-react';

export function CommandSnippet({ command, note, label }: { command: string; note?: string; label?: string }) {
  const [copied, copy] = useCopyToClipboard();
  return (
    <div className="flex min-w-0 flex-col gap-1" data-testid="fleet-command">
      {label && <span className="text-muted-foreground text-xs">{label}</span>}
      <span className="fleet-command">
        <code className="min-w-0 font-mono text-xs wrap-anywhere select-all sm:text-sm">{command}</code>
        <Button
          type="quaternary"
          theme="outline"
          size="xs"
          htmlType="button"
          className="bg-card shrink-0"
          aria-label={copied ? COMMAND_WORDS.copied : COMMAND_WORDS.copy(command)}
          icon={<Icon icon={copied ? CheckIcon : CopyIcon} size={12} />}
          onClick={() => void copy(command)}>
          {copied ? COMMAND_WORDS.copied : COMMAND_WORDS.copyShort}
        </Button>
      </span>
      {note && <span className="text-muted-foreground text-xs">{note}</span>}
    </div>
  );
}
