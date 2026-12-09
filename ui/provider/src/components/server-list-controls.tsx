// The Servers list's controls at fleet scale: built-in view tabs, Copy link,
// Group by, and the facet sidebar with counts (asset-clarity §3, slice P1).
// Every control writes the address, so a copied link reproduces the list.

import { Button } from '@datum-cloud/datum-ui/button';
import { Checkbox } from '@datum-cloud/datum-ui/checkbox';
import { Label } from '@datum-cloud/datum-ui/label';
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@datum-cloud/datum-ui/collapsible';
import { useBreakpoint, useCopyToClipboard } from '@datum-cloud/datum-ui/hooks';
import { Tabs, TabsLinkTrigger, TabsList } from '@datum-cloud/datum-ui/tabs';
import { Text } from '@datum-cloud/datum-ui/typography';
import { ChevronDown, ChevronUp, Link2 } from 'lucide-react';
import { useId, useState } from 'react';
import { Link } from 'react-router';
import {
  SERVER_FACET_WORDS,
  SERVER_GROUP_WORDS,
  SERVER_LIST_WORDS,
  SERVER_VIEW_WORDS,
  type ServerFacetKey,
  type ServerGroupKey,
  type ServerViewKey,
} from '../../../shared/wording';
import { GROUP_KEYS, VIEW_KEYS, type FacetOption } from '../lib/server-facets';
import { FieldSelect } from './field-select';
import { Panel } from './fleet-ui';
import './server-list.css';

const count = (value: number) => value.toLocaleString('en-US');

/** The built-in views as link tabs, each with the servers it shows under the current facets. */
export function ServerViewTabs({ view, counts, hrefFor }: { view: ServerViewKey; counts: Record<ServerViewKey, number>; hrefFor: (view: ServerViewKey) => string }) {
  return (
    // The line variant scrolls sideways on its own when the tabs outgrow a phone.
    <Tabs value={view} activationMode="manual" className="min-w-0">
      <TabsList variant="line" aria-label="Server views" data-testid="fleet-plugin-server-views">
        {VIEW_KEYS.map((key) => (
          <TabsLinkTrigger
            key={key}
            value={key}
            href={hrefFor(key)}
            linkComponent={Link}
            aria-current={key === view ? 'page' : undefined}
            aria-controls={undefined}
            data-view={key}
            onKeyDown={(event) => { if (event.key === ' ') { event.preventDefault(); event.currentTarget.click(); } }}>
            {SERVER_VIEW_WORDS[key]}
            <Text size="xs" textColor="muted" className="tabular-nums" data-testid="fleet-plugin-server-view-count"> {count(counts[key])}</Text>
          </TabsLinkTrigger>
        ))}
      </TabsList>
    </Tabs>
  );
}

/** Copies the page's address, which holds the view, facets, grouping and search. */
export function CopyLinkButton({ onResult }: { onResult: (message: string) => void }) {
  const [, copy] = useCopyToClipboard();
  return (
    <Button
      type="secondary"
      theme="outline"
      size="small"
      htmlType="button"
      icon={<Link2 size={14} aria-hidden="true" />}
      data-testid="fleet-plugin-server-copy-link"
      onClick={async () => onResult((await copy(globalThis.location.href)) ? SERVER_LIST_WORDS.copied : SERVER_LIST_WORDS.copyFailed)}>
      {SERVER_LIST_WORDS.copyLink}
    </Button>
  );
}

export function GroupBySelect({ value, onChange }: { value: ServerGroupKey; onChange: (group: ServerGroupKey) => void }) {
  return (
    <label className="inline-flex items-center gap-2">
      <Text size="sm" textColor="muted">{SERVER_LIST_WORDS.groupBy}</Text>
      <FieldSelect
        aria-label={SERVER_LIST_WORDS.groupBy}
        value={value === 'none' ? '' : value}
        none={SERVER_GROUP_WORDS.none}
        onValueChange={(next) => onChange((next || 'none') as ServerGroupKey)}
        options={GROUP_KEYS.filter((key) => key !== 'none').map((key) => ({ value: key, label: SERVER_GROUP_WORDS[key] }))}
      />
    </label>
  );
}

/** A facet shows this many options before "Show more". */
const FACET_SHOWN = 8;

function Facet({ facet, options, onToggle }: { facet: ServerFacetKey; options: FacetOption[]; onToggle: (facet: ServerFacetKey, key: string) => void }) {
  const [all, setAll] = useState(false);
  const id = useId();
  // Selected options always show, even past the cut.
  const shown = all ? options : options.filter((option, index) => index < FACET_SHOWN || option.selected);
  const hidden = options.length - shown.length;
  return (
    <section className="flex flex-col gap-1" aria-labelledby={`${id}-heading`} data-testid="fleet-plugin-server-facet" data-facet={facet}>
      <Text as="h3" id={`${id}-heading`} size="xs" weight="semibold" textColor="muted" className="uppercase tracking-wide">{SERVER_FACET_WORDS[facet]}</Text>
      <ul className="flex flex-col">
        {shown.map((option) => {
          const inputId = `${id}-${option.key}`;
          return (
            <li key={option.key} className="fleet-facet-option flex items-center gap-2 py-1">
              <Checkbox id={inputId} checked={option.selected} onCheckedChange={() => onToggle(facet, option.key)} data-value={option.key} />
              <Label htmlFor={inputId} className="min-w-0 flex-1 cursor-pointer font-normal">{option.label}</Label>
              <Text size="xs" textColor="muted" className="tabular-nums" data-testid="fleet-plugin-server-facet-count" data-value={option.key}>{count(option.count)}</Text>
            </li>
          );
        })}
      </ul>
      {hidden > 0 && (
        <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link" onClick={() => setAll(true)}>
          {SERVER_LIST_WORDS.showMore(hidden)}
        </Button>
      )}
    </section>
  );
}

/**
 * Facets with counts. On a phone the sidebar folds behind a Filters button
 * above the table, saying how many filters apply.
 */
export function FacetSidebar({ facets, active, onToggle, onClear }: { facets: { facet: ServerFacetKey; options: FacetOption[] }[]; active: number; onToggle: (facet: ServerFacetKey, key: string) => void; onClear?: () => void }) {
  const phone = useBreakpoint() === 'mobile';
  const [open, setOpen] = useState(false);
  const body = (
    <div className="flex flex-col gap-4" data-testid="fleet-plugin-server-facets">
      {facets.filter(({ options }) => options.length > 0).map(({ facet, options }) => <Facet key={facet} facet={facet} options={options} onToggle={onToggle} />)}
    </div>
  );
  const clear = active > 0 && onClear && (
    <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link" onClick={onClear}>{SERVER_LIST_WORDS.clear}</Button>
  );
  if (!phone) return <aside className="w-56 shrink-0" aria-label={SERVER_LIST_WORDS.filters}><Panel title={SERVER_LIST_WORDS.filters} aside={clear}>{body}</Panel></aside>;
  const Chevron = open ? ChevronUp : ChevronDown;
  return (
    <Collapsible open={open} onOpenChange={setOpen} className="flex flex-col gap-3">
      <CollapsibleTrigger asChild>
        <Button type="secondary" theme="outline" size="small" htmlType="button" className="self-start" aria-expanded={open} icon={<Chevron size={14} aria-hidden="true" />} iconPosition="right">
          {SERVER_LIST_WORDS.filters}{active > 0 && ` (${active})`}
        </Button>
      </CollapsibleTrigger>
      <CollapsibleContent>
        <aside aria-label={SERVER_LIST_WORDS.filters}>{body}</aside>
      </CollapsibleContent>
    </Collapsible>
  );
}
