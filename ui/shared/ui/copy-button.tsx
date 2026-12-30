// A small Copy button for a value shown beside it: a command, an address.

import { COMMAND_WORDS } from '../wording';
import { Button } from '@datum-cloud/datum-ui/button';
import { useCopyToClipboard } from '@datum-cloud/datum-ui/hooks';
import { Icon } from '@datum-cloud/datum-ui/icons';
import { CheckIcon, CopyIcon } from 'lucide-react';

export function CopyButton({ value, className }: { value: string; className?: string }) {
  const [copied, copy] = useCopyToClipboard();
  return (
    <Button
      type="quaternary"
      theme="outline"
      size="xs"
      htmlType="button"
      className={`fleet-copy shrink-0 ${className ?? ''}`}
      aria-label={copied ? COMMAND_WORDS.copied : COMMAND_WORDS.copy(value)}
      icon={<Icon icon={copied ? CheckIcon : CopyIcon} size={12} />}
      onClick={() => void copy(value)}>
      {copied ? COMMAND_WORDS.copied : COMMAND_WORDS.copyShort}
    </Button>
  );
}
