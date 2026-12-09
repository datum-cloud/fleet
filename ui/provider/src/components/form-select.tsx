// Form.Select hands its Select `undefined` until a value is chosen and a
// string after, which React reports as an uncontrolled Select becoming
// controlled. This one keeps the Select controlled from the start: '' is
// "nothing chosen", and the placeholder shows for it.

import { Form } from '@datum-cloud/datum-ui/form';
import { Select, SelectContent, SelectTrigger, SelectValue } from '@datum-cloud/datum-ui/select';
import type { ReactNode } from 'react';

export function ControlledFormSelect({ placeholder, disabled, children }: { placeholder?: string; disabled?: boolean; children: ReactNode }) {
  const { id, errors, disabled: fieldDisabled, fieldState } = Form.useFieldContext() as ReturnType<typeof Form.useFieldContext> & {
    fieldState?: { value?: unknown; change: (value: string) => void; blur: () => void };
  };
  const invalid = !!errors && errors.length > 0;
  const value = fieldState?.value == null ? '' : String(fieldState.value);
  return (
    <Select value={value} onValueChange={(next) => fieldState?.change(next)} disabled={disabled ?? fieldDisabled}>
      <SelectTrigger id={id} aria-invalid={invalid || undefined} aria-describedby={invalid ? `${id}-error` : undefined} onBlur={() => fieldState?.blur()}>
        <SelectValue placeholder={placeholder} />
      </SelectTrigger>
      <SelectContent>{children}</SelectContent>
    </Select>
  );
}
