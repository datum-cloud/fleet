import type { AssignmentRow } from './assignment-table';
import { writeFailure } from '../lib/failure';
import { ControlledFormSelect } from './form-select';
import { StatePopover } from './state-popover';
import { keepOpen, RevalidateAfterSubmit } from './offering-dialog';
import type { ShownOffering } from './offering-table';
import { PLUGIN_ID, PROVIDER_PROJECT, useCreateOfferingAssignment, usePatchOfferingAssignment } from '../lib/api';
import {
  ALL_CONSUMERS,
  ALL_CONSUMERS_LABEL,
  audienceFromValue,
  audienceValue,
  profilesPatch,
  restriction,
  statePatch,
  toRawAssignment,
} from '../lib/offerings';
import { customerProjects, useProjectLabelState } from '../lib/reservation';
import type { OfferingAssignment } from '../types';
import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { Checkbox } from '@datum-cloud/datum-ui/checkbox';
import { Form } from '@datum-cloud/datum-ui/form';
import { ConformAdapter } from '@datum-cloud/datum-ui/form/adapters/conform';
import { Label } from '@datum-cloud/datum-ui/label';
import { Text } from '@datum-cloud/datum-ui/typography';
import { useQuery } from '@tanstack/react-query';
import { z } from 'zod';

const DIALOG_CLASS = 'w-full focus:ring-0 focus:outline-none sm:max-w-lg';
const CHOOSE_PROFILE = 'Choose at least one hardware profile.';

const profileFields = {
  mode: z.enum(['AllSupported', 'Selected']),
  profiles: z.array(z.string()).optional(),
};
const needsProfiles = (values: { mode: string; profiles?: string[] }) => values.mode !== 'Selected' || (values.profiles?.length ?? 0) > 0;

export const profilesSchema = z.object(profileFields).refine(needsProfiles, { path: ['profiles'], message: CHOOSE_PROFILE });
export const addAssignmentSchema = z
  .object({ audience: z.string({ error: 'Choose who gets it.' }).min(1, 'Choose who gets it.'), ...profileFields })
  .refine(needsProfiles, { path: ['profiles'], message: CHOOSE_PROFILE });

function ErrorAlert({ error }: { error: Error | null | undefined }) {
  return error ? (
    <Alert variant="destructive">
      <AlertDescription>{writeFailure(error).reason}</AlertDescription>
    </Alert>
  ) : null;
}

// All, or a choice among the profiles the offering supports. A selected
// profile the offering has since dropped stays listed so it can be removed.
function ProfileFields({ supported, selected = [] }: { supported: string[]; selected?: string[] }) {
  const names = [...new Set([...supported, ...selected])].sort();
  return (
    <>
      <Form.Field name="mode" label="Hardware profiles" required>
        <ControlledFormSelect>
          <Form.SelectItem value="AllSupported">All</Form.SelectItem>
          <Form.SelectItem value="Selected">Selected</Form.SelectItem>
        </ControlledFormSelect>
      </Form.Field>
      <Form.When field="mode" is="Selected">
        <Form.Field name="profiles">
          <div className="flex flex-col gap-2" data-testid="fleet-plugin-assignment-profiles">
            {names.map((name) => (
              <Label key={name} className="flex items-center gap-2">
                <Checkbox name="profiles" value={name} defaultChecked={selected.includes(name)} />
                <Text weight="medium">{name}</Text>
                {!supported.includes(name) && <Text textColor="muted">Not offered</Text>}
              </Label>
            ))}
          </div>
        </Form.Field>
      </Form.When>
    </>
  );
}

/**
 * Grants one offering to every consumer project or to one project, picked
 * from the projects that consume Metal now, as the Reserve dialog does. An
 * audience that already holds an assignment of this offering is not offered.
 */
export function AddAssignmentDialog({
  offering,
  assignments,
  onClose,
  onDone,
}: {
  offering: ShownOffering | undefined;
  assignments: OfferingAssignment[];
  onClose: () => void;
  /** Called with what the write did, once it is done. */
  onDone?: (result: string) => void;
}) {
  const projects = useQuery({ queryKey: [PLUGIN_ID, 'metal-customers', PROVIDER_PROJECT], queryFn: customerProjects, enabled: !!offering, retry: false });
  // Projects are listed once their labels answer, so names do not change under the pointer.
  const { label, pending } = useProjectLabelState(projects.data ?? []);
  const loading = projects.isPending || pending;
  const mutation = useCreateOfferingAssignment();
  const taken = new Set(assignments.filter((a) => a.offering === offering?.name).map((a) => audienceValue(a.audience)));
  const choices = [...(projects.data ?? [])].filter((name) => !taken.has(name)).sort((a, b) => label(a).localeCompare(label(b)));
  const close = () => {
    mutation.reset();
    onClose();
  };
  return (
    <ConformAdapter>
      <Form.Dialog
        // Cancel and Escape close it; the header X has no accessible name and would take first focus.
        showHeaderClose={false}
        key={offering?.name}
        open={!!offering}
        onOpenChange={(open) => !open && close()}
        title={`Grant access to ${offering?.shown ?? ''}`}
        schema={addAssignmentSchema}
        defaultValues={{ mode: 'AllSupported' }}
        onSubmit={async (values) => {
          if (!offering) return;
          const audience = audienceFromValue(values.audience);
          await mutation.mutateAsync(toRawAssignment(offering.name, audience, restriction(values.mode, values.profiles)));
          onDone?.(`Granted ${offering.shown} to ${audience.kind === 'all' ? ALL_CONSUMERS_LABEL.toLowerCase() : label(audience.project)}.`);
        }}
        onError={keepOpen}
        loading={mutation.isPending}
        submitText="Grant access"
        submitTextLoading="Granting..."
        className={DIALOG_CLASS}>
        <div className="space-y-4 px-5" data-testid="fleet-plugin-assignment-form">
          <RevalidateAfterSubmit />
          <ErrorAlert error={mutation.error ?? projects.error} />
          {offering?.reservedOnly && (
            <StatePopover
              label="Reserved only: not needed"
              reason={`A project with a server in ${offering.capacityPool ?? 'its pool'} reserved for it holds ${offering.shown} without an access grant. An access grant adds nothing more: it still serves only servers reserved for the project.`}
              testId="fleet-plugin-assignment-not-needed"
            />
          )}
          <Form.Field name="audience" label="Project" required>
            <ControlledFormSelect placeholder={loading ? 'Loading…' : 'Choose who gets it'}>
              {!taken.has(ALL_CONSUMERS) && <Form.SelectItem value={ALL_CONSUMERS}>{ALL_CONSUMERS_LABEL}</Form.SelectItem>}
              {!loading && choices.map((name) => (
                <Form.SelectItem key={name} value={name}>
                  {label(name)}
                </Form.SelectItem>
              ))}
            </ControlledFormSelect>
          </Form.Field>
          {offering && <ProfileFields supported={offering.allowedProfiles} />}
        </div>
      </Form.Dialog>
    </ConformAdapter>
  );
}

/** Changes which of the offering's profiles an assignment grants. The offering and audience are fixed. */
export function AssignmentProfilesDialog({
  assignment,
  supported,
  onClose,
  onDone,
}: {
  assignment: AssignmentRow | undefined;
  /** The offering's profiles; empty when the offering is missing. */
  supported: string[];
  onClose: () => void;
  onDone?: (result: string) => void;
}) {
  const mutation = usePatchOfferingAssignment();
  const selected = assignment?.profiles.mode === 'Selected' ? assignment.profiles.profiles : [];
  const close = () => {
    mutation.reset();
    onClose();
  };
  return (
    <ConformAdapter>
      <Form.Dialog
        // Cancel and Escape close it; the header X has no accessible name and would take first focus.
        showHeaderClose={false}
        key={`${assignment?.name}/${assignment?.generation}`}
        open={!!assignment}
        onOpenChange={(open) => !open && close()}
        title={`Hardware profiles for ${assignment?.audienceText ?? ''}`}
        description={assignment?.offeringLabel}
        schema={profilesSchema}
        defaultValues={{ mode: assignment?.profiles.mode ?? 'AllSupported' }}
        onSubmit={async (values) => {
          if (!assignment) return;
          await mutation.mutateAsync({ name: assignment.name, patch: profilesPatch(restriction(values.mode, values.profiles)) });
          onDone?.(`Changed the hardware profiles of ${assignment.shown}.`);
        }}
        onError={keepOpen}
        loading={mutation.isPending}
        submitText="Save"
        submitTextLoading="Saving..."
        className={DIALOG_CLASS}>
        <div className="space-y-4 px-5" data-testid="fleet-plugin-assignment-profiles-form">
          <RevalidateAfterSubmit />
          <ErrorAlert error={mutation.error} />
          {assignment && <ProfileFields supported={supported} selected={selected} />}
        </div>
      </Form.Dialog>
    </ConformAdapter>
  );
}

/** What suspending or resuming does, in one sentence. */
export function stateEffect(next: 'Active' | 'Suspended', all: boolean): string {
  const who = all ? 'Consumer projects' : 'The project';
  return next === 'Suspended'
    ? `Bound Machines keep running; ${who.toLowerCase()} can no longer create new ones from this offering.`
    : `${who} can create Machines from this offering again.`;
}

/** Suspends an Active assignment or resumes a Suspended one. Existing machines are unaffected either way. */
export function AssignmentStateDialog({ assignment, onClose, onDone }: { assignment: AssignmentRow | undefined; onClose: () => void; onDone?: (result: string) => void }) {
  const mutation = usePatchOfferingAssignment();
  const next = assignment?.state === 'Suspended' ? 'Active' : 'Suspended';
  const verb = next === 'Active' ? 'Resume' : 'Suspend';
  const close = () => {
    mutation.reset();
    onClose();
  };
  return (
    <ConformAdapter>
      <Form.Dialog
        // Cancel and Escape close it; the header X has no accessible name and would take first focus.
        showHeaderClose={false}
        key={assignment?.name}
        open={!!assignment}
        onOpenChange={(open) => !open && close()}
        title={`${verb} ${assignment?.offeringLabel ?? ''} for ${assignment?.audienceText ?? ''}?`}
        schema={z.object({})}
        onSubmit={async () => {
          if (!assignment) return;
          await mutation.mutateAsync({ name: assignment.name, patch: statePatch(next) });
          onDone?.(`${next === 'Active' ? 'Resumed' : 'Suspended'} ${assignment.shown}.`);
        }}
        onError={keepOpen}
        loading={mutation.isPending}
        submitType={next === 'Suspended' ? 'danger' : 'primary'}
        submitText={verb}
        submitTextLoading="Saving..."
        className={DIALOG_CLASS}>
        <div className="space-y-4 px-5" data-testid="fleet-plugin-assignment-state-form">
          <ErrorAlert error={mutation.error} />
          {assignment && <Text as="p" data-testid="fleet-plugin-assignment-state-effect">{stateEffect(next, assignment.audience.kind === 'all')}</Text>}
        </div>
      </Form.Dialog>
    </ConformAdapter>
  );
}
