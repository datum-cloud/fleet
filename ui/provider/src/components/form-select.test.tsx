import { Form } from '@datum-cloud/datum-ui/form';
import { ConformAdapter } from '@datum-cloud/datum-ui/form/adapters/conform';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { z } from 'zod';
import { ControlledFormSelect } from './form-select';

const schema = z.object({ project: z.string({ error: 'Choose a project.' }).min(1, 'Choose a project.') });

function renderDialog(onSubmit: (values: { project: string }) => void) {
  return render(
    <ConformAdapter>
      <Form.Dialog open onOpenChange={() => {}} showHeaderClose={false} title="Pick" schema={schema} onSubmit={onSubmit} submitText="Save">
        <div data-testid="pick-form">
          <Form.Field name="project" label="Project" required>
            <ControlledFormSelect placeholder="Choose a project">
              <Form.SelectItem value="alpha">Alpha</Form.SelectItem>
              <Form.SelectItem value="bravo">Bravo</Form.SelectItem>
            </ControlledFormSelect>
          </Form.Field>
        </div>
      </Form.Dialog>
    </ConformAdapter>
  );
}

afterEach(() => vi.restoreAllMocks());

describe('ControlledFormSelect', () => {
  it('stays controlled from nothing chosen to a choice, and submits the choice', async () => {
    const errors = vi.spyOn(console, 'error').mockImplementation(() => {});
    const warns = vi.spyOn(console, 'warn').mockImplementation(() => {});
    const onSubmit = vi.fn();
    renderDialog(onSubmit);
    expect(screen.getByRole('combobox', { name: 'Project' })).toHaveTextContent('Choose a project');

    const native = (await screen.findByTestId('pick-form')).ownerDocument.querySelector('select') as HTMLSelectElement;
    fireEvent.change(native, { target: { value: 'bravo' } });
    await waitFor(() => expect(screen.getByRole('combobox', { name: 'Project' })).toHaveTextContent('Bravo'));
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));

    await waitFor(() => expect(onSubmit).toHaveBeenCalled());
    expect(onSubmit.mock.calls[0][0]).toEqual({ project: 'bravo' });
    const warnings = [...errors.mock.calls, ...warns.mock.calls].map((call) => String(call[0])).filter((text) => /uncontrolled|controlled/i.test(text));
    expect(warnings).toEqual([]);
  });

  it('marks the trigger invalid and names the error when nothing is chosen', async () => {
    renderDialog(vi.fn());
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    const trigger = screen.getByRole('combobox', { name: 'Project' });
    await waitFor(() => expect(trigger).toHaveAttribute('aria-invalid', 'true'));
    expect(document.getElementById(trigger.getAttribute('aria-describedby') as string)).toHaveTextContent('Choose a project.');
  });
});
