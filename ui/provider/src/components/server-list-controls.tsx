// The Servers list's controls at fleet scale: built-in view tabs, Copy link,
// Group by, and the facets with counts in the Filter panel (asset-clarity §3, slice P1).
// Every control writes the address, so a copied link reproduces the list.

import { Button } from '@datum-cloud/datum-ui/button';
import { useCopyToClipboard } from '@datum-cloud/datum-ui/hooks';
import { Tabs, TabsLinkTrigger, TabsList } from '@datum-cloud/datum-ui/tabs';
import { Text } from '@datum-cloud/datum-ui/typography';
import { Link2 } from 'lucide-react';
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
import { FilterSelect } from './filter-panel';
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

/** `omit` leaves groupings out, such as Facility on a page already scoped to a site. */
export function GroupBySelect({ value, onChange, omit = [] }: { value: ServerGroupKey; onChange: (group: ServerGroupKey) => void; omit?: ServerGroupKey[] }) {
  return (
    <label className="inline-flex items-center gap-2">
      <Text size="sm" textColor="muted">{SERVER_LIST_WORDS.groupBy}</Text>
      <FieldSelect
        aria-label={SERVER_LIST_WORDS.groupBy}
        value={value === 'none' ? '' : value}
        none={SERVER_GROUP_WORDS.none}
        onValueChange={(next) => onChange((next || 'none') as ServerGroupKey)}
        options={GROUP_KEYS.filter((key) => key !== 'none' && !omit.includes(key)).map((key) => ({ value: key, label: SERVER_GROUP_WORDS[key] }))}
      />
    </label>
  );
}

/**
 * One labelled multi-select per facet, for the Filter panel. Each option
 * carries the number of servers it would show given every other filter;
 * options chosen in one facet are OR'd, facets are AND'd.
 */
export function FacetFields({ facets, onChoose }: { facets: { facet: ServerFacetKey; options: FacetOption[] }[]; onChoose: (facet: ServerFacetKey, keys: string[]) => void }) {
  return <>
    {facets.filter(({ options }) => options.length > 0).map(({ facet, options }) => (
      <FilterSelect
        key={facet}
        multiple
        label={SERVER_FACET_WORDS[facet]}
        aria-label={`Filter by ${SERVER_FACET_WORDS[facet].toLowerCase()}`}
        data-facet={facet}
        none={SERVER_LIST_WORDS.allOptions}
        value={options.filter((option) => option.selected).map((option) => option.key)}
        onChange={(keys) => onChoose(facet, keys)}
        options={options.map((option) => ({ value: option.key, label: `${option.label} (${count(option.count)})` }))}
      />
    ))}
  </>;
}
