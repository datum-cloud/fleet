// A row's actions as a real menu: the trigger declares a menu and opens one
// (role="menu"), arrow keys move between items, Escape closes it and returns
// focus to the trigger. An action that does not apply to the row now is
// listed disabled, with its reason under it, so the reason is readable on a
// phone; one that never applies is not listed.

import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@datum-cloud/datum-ui/dropdown';
import { Button } from '@datum-cloud/datum-ui/button';
import { Ellipsis } from 'lucide-react';
import './capacity.css';

export interface RowAction {
  key: string;
  label: string;
  onSelect: () => void;
  destructive?: boolean;
  /** Why the action is not available now; the item is disabled and shows it. */
  disabledReason?: string;
}

export function RowMenu({ label, actions }: { label: string; actions: RowAction[] }) {
  if (!actions.length) return null;
  return (
    <DropdownMenu modal={false}>
      <DropdownMenuTrigger asChild>
        <Button type="secondary" theme="borderless" size="icon" htmlType="button" className="fleet-row-menu-trigger" aria-label={label} data-testid="fleet-plugin-row-menu" icon={<Ellipsis size={18} aria-hidden="true" />} />
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="fleet-row-menu" aria-label={label}>
        {actions.map((action) => (
          <DropdownMenuItem
            key={action.key}
            variant={action.destructive ? 'destructive' : 'default'}
            disabled={!!action.disabledReason}
            onSelect={action.onSelect}
            className="fleet-row-menu-item"
            aria-description={action.disabledReason}>
            <span>{action.label}</span>
            {action.disabledReason && <span className="fleet-row-menu-reason">{action.disabledReason}</span>}
          </DropdownMenuItem>
        ))}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}
