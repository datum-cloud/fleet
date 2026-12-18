import { Badge } from '@datum-cloud/datum-ui/badge';
import { Button } from '@datum-cloud/datum-ui/button';
import { Label } from '@datum-cloud/datum-ui/label';
import { MultiSelect } from '@datum-cloud/datum-ui/multi-select';
import { Popover, PopoverContent, PopoverTrigger } from '@datum-cloud/datum-ui/popover';
import { SlidersHorizontal } from 'lucide-react';
import { type ReactNode } from 'react';
import { FieldSelect } from './field-select';
import './physical-inventory.css';

/**
 * The list toolbar's one Filter button, as Inventory and Servers show it: a
 * borderless button with the number of filters that apply, opening a panel
 * with one labelled field per filter and Clear filters at its foot.
 */
export function FilterPanel({ label, active, disabled, onClear, wide, children }: {
  /** The panel's accessible name, such as "Filter devices". */
  label: string;
  /** How many filters apply; shown on the button. */
  active: number;
  disabled?: boolean;
  onClear?: () => void;
  /** Many fields: two columns where the screen has room. */
  wide?: boolean;
  children: ReactNode;
}) {
  return <Popover>
    <PopoverTrigger asChild>
      <Button type="secondary" theme="borderless" size="small" htmlType="button" disabled={disabled} aria-label={active ? `Filter, ${active} active` : 'Filter'} icon={<SlidersHorizontal size={16} aria-hidden="true" />} data-testid="fleet-plugin-filter-button">
        <span className="inventory-filter-label">Filter</span>{active > 0 && <Badge type="primary" theme="solid" className="inventory-filter-count" aria-hidden="true">{active}</Badge>}
      </Button>
    </PopoverTrigger>
    <PopoverContent align="end" className={wide ? 'inventory-filter-panel inventory-filter-panel-wide' : 'inventory-filter-panel'} aria-label={label}>
      {children}
      <Button type="secondary" theme="outline" size="small" htmlType="button" disabled={!active || !onClear} onClick={onClear}>Clear filters</Button>
    </PopoverContent>
  </Popover>;
}

/** One labelled field in the Filter panel. */
export function FilterField({ label, children }: { label: string; children: ReactNode }) {
  return <Label className="inventory-filter-field">{label}{children}</Label>;
}

/** Only a real change of the chosen values is passed on, so an unchanged report never rewrites the address. */
const sameValues = (a: string[], b: string[]) => a.length === b.length && a.every((value) => b.includes(value));

/**
 * A labelled dropdown in the Filter panel. Single (Inventory's fields) picks
 * one option or `none`; `multiple` (Servers' facets) picks any number with
 * datum-ui's MultiSelect, which reads as OR within the field.
 */
export function FilterSelect(props: { label: string; 'aria-label': string; none: string; options: { value: string; label: string }[]; 'data-facet'?: string } & (
  | { multiple?: false; value: string; onChange: (value: string) => void }
  | { multiple: true; value: string[]; onChange: (values: string[]) => void }
)) {
  const { label, none, options } = props;
  return <FilterField label={label}>
    {props.multiple
      ? <MultiSelect aria-label={props['aria-label']} data-facet={props['data-facet']} className="inventory-filter-multi" value={props.value} onValueChange={(next) => { if (!sameValues(next, props.value)) props.onChange(next); }} options={options} placeholder={none} maxCount={2} responsive={false} />
      : <FieldSelect aria-label={props['aria-label']} data-facet={props['data-facet']} value={props.value} onValueChange={props.onChange} none={none} options={options} />}
  </FilterField>;
}
