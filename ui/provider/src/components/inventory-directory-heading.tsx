import { Button } from '@datum-cloud/datum-ui/button';
import { Input } from '@datum-cloud/datum-ui/input';
import { Label } from '@datum-cloud/datum-ui/label';
import { Plus, RefreshCw, Search } from 'lucide-react';
import { type ReactNode } from 'react';
import { useSearchParams } from 'react-router';
import { useSearchDraft } from '../lib/use-search-draft';
import { FieldSelect } from './field-select';
import { FilterField, FilterPanel } from './filter-panel';
import { sections } from './inventory-navigation';
import './physical-inventory.css';

type Section = typeof sections[number];

/** The directory's only heading. The category switcher shows where the reader is, so it is not visible. */
export function InventoryDirectoryHeading({ section }: { section: Section }) {
  return <h1 className="sr-only">{section.title}</h1>;
}

export function InventoryPendingShell({ children }: { children: ReactNode }) {
  const [params] = useSearchParams();
  const section = sections.find(item => item.kind === params.get('kind')) ?? sections[0];
  return <section className="fleet-inventory" aria-label="Physical inventory"><div className="inventory-body"><InventoryDirectoryHeading section={section} /><InventoryToolbar section={section} />{children}</div></section>;
}

/** The disabled Create button that holds the slot until management access resolves. */
function CreatePlaceholder({ section }: { section: Section }) {
  if (!['Facility', 'Rack', 'Device', 'Cable', 'DeviceClaim'].includes(section.kind)) return null;
  return <><div className="inventory-management-controls"><Button type="secondary" theme="outline" size="small" htmlType="button" disabled icon={<Plus size={16} aria-hidden="true" />}>Create {section.kind === 'DeviceClaim' ? 'planned slot' : section.kind.toLowerCase()}</Button></div><p role="status" className="inventory-management-status" /></>;
}

/** The search box applies after a typing pause, or at once on Enter; the URL keeps the applied value. */
function SearchField({ section, search, onSearch }: { section: Section; search: string; onSearch?: (value: string) => void }) {
  const { draft, change, flush } = useSearchDraft(search, value => onSearch?.(value));
  return <form className="inventory-search-form" role="search" onSubmit={event => { event.preventDefault(); flush(); }}>
    <Label className="inventory-search"><Search size={18} aria-hidden="true" /><Input aria-label={`Search ${section.title.toLowerCase()}`} placeholder={`Search ${section.title.toLowerCase()}…`} value={draft} disabled={!onSearch} type="search"
      onChange={event => change(event.target.value)} /></Label>
  </form>;
}

/**
 * The list toolbar in staff-portal's list style: one row with the category
 * switcher laid over its left end (by the page frame), a borderless search,
 * one Filter popover for facility and model, then Refresh and Create.
 */
export function InventoryToolbar({ section, search = '', onSearch, searchKey, location = '', onLocation, facilities = [], model = '', onModel, models = [], capacity = '', onCapacity, capacities = [], capacityBlocked, onClear, onRetry, management }: {
  section: Section; search?: string; onSearch?: (value: string) => void;
  /** Changing it remounts the search box, dropping text not yet applied (Clear filters). */
  searchKey?: number;
  location?: string; onLocation?: (value: string) => void; facilities?: { value: string; label: string }[];
  model?: string; onModel?: (value: string) => void; models?: string[];
  /** Devices only: servers by capacity state. */
  capacity?: string; onCapacity?: (value: string) => void; capacities?: { value: string; label: string }[];
  /** Why the capacity filter cannot apply now; it is disabled and says so, and no row is hidden by it. */
  capacityBlocked?: string;
  onClear?: () => void; onRetry?: () => void; management?: ReactNode;
}) {
  const hasLocation = ['Device', 'DeviceClaim', 'Rack', 'PowerFeed'].includes(section.kind);
  const hasModel = ['Device', 'Cable'].includes(section.kind);
  const modelWord = section.kind === 'Cable' ? 'medium' : 'model';
  const hasCapacity = section.kind === 'Device';
  const active = [hasLocation && location, hasModel && model, hasCapacity && !capacityBlocked && capacity].filter(Boolean).length;
  return <div className="inventory-toolbar">
    <SearchField key={searchKey} section={section} search={search} onSearch={onSearch} />
    {(hasLocation || hasModel) && <FilterPanel label={`Filter ${section.title.toLowerCase()}`} active={active} disabled={!onLocation && !onModel} onClear={onClear}>
      {hasLocation && <FilterField label="Facility"><FieldSelect aria-label="Filter by facility" value={location} disabled={!onLocation} onValueChange={value => onLocation?.(value)} none="All facilities" options={facilities} /></FilterField>}
      {hasCapacity && <FilterField label="Sale"><FieldSelect aria-label="Filter by sale state" value={capacityBlocked ? '' : capacity} disabled={!onCapacity || !!capacityBlocked} onValueChange={value => onCapacity?.(value)} none="All devices" options={capacities} />{capacityBlocked && <span className="inventory-muted" data-testid="inventory-capacity-filter-blocked">{capacityBlocked}</span>}</FilterField>}
      {hasModel && <FilterField label={section.kind === 'Cable' ? 'Medium' : 'Model'}><FieldSelect aria-label={`Filter by ${modelWord}`} value={model} disabled={!onModel} onValueChange={value => onModel?.(value)} none={section.kind === 'Cable' ? 'All media' : 'All models'} options={models.map(value => ({ value, label: value }))} /></FilterField>}
    </FilterPanel>}
    <div className="inventory-toolbar-actions">
      <Button type="secondary" theme="borderless" size="icon" htmlType="button" disabled={!onRetry} onClick={onRetry} aria-label="Refresh inventory" title="Refresh inventory" icon={<RefreshCw size={16} aria-hidden="true" />} />
      {management ?? <CreatePlaceholder section={section} />}
    </div>
  </div>;
}
