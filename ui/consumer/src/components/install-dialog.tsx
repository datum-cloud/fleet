import { canInstall, predecessorOf, samePredecessor, unfinishedInstall, type InstallPlan, type OsImage } from '../installs';
import { sameRequest, useCreateInstall, useImages, useReadInstalls, useReadMachine, type ApiError, type CreateInstallInput } from '../lib/api';
import { holdsPrivateKey, parseSshKeys, publicKeys, reusableKeys } from '../lib/ssh-keys';
import type { ExpectedPredecessor } from '../../../shared/installation-api';
import { INSTALL_WORDS, type OsStateKey } from '../../../shared/wording';
import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { Button } from '@datum-cloud/datum-ui/button';
import { Dialog } from '@datum-cloud/datum-ui/dialog';
import { Form } from '@datum-cloud/datum-ui/form';
import { ConformAdapter } from '@datum-cloud/datum-ui/form/adapters/conform';
import { Skeleton } from '@datum-cloud/datum-ui/skeleton';
import { toast } from '@datum-cloud/datum-ui/toast';
import { Text } from '@datum-cloud/datum-ui/typography';
import { HardDriveIcon, MinusIcon, PowerIcon, TriangleAlertIcon, type LucideIcon } from 'lucide-react';
import { useEffect, useRef, useState, type FormEvent, type ReactNode } from 'react';
import { useParams } from 'react-router';
import { z } from 'zod';

const WORDS = INSTALL_WORDS.dialog;
const ERRORS = INSTALL_WORDS.errors;

/** What the dialog was opened for. It keeps these values however the page changes under it. */
export interface InstallRequest {
  /** New each time the dialog opens, so the form starts afresh. */
  id: number;
  /** The Installation's name, chosen when the dialog opens: a second click or a retry finds the first request. */
  name: string;
  action: 'install' | 'reinstall' | 'retry';
  machineName: string;
  machineUID?: string;
  /** The OS state when the dialog opened. A request sent after it changed is refused. */
  osState?: OsStateKey;
  predecessor: ExpectedPredecessor;
  plan: InstallPlan;
  /** The last install's image and keys. */
  image?: string;
  keys: string[];
}

const formSchema = (images: OsImage[]) =>
  z
    .object({
      image: z.string({ error: WORDS.chooseImage }).min(1, WORDS.chooseImage),
      keys: z.string().optional(),
      noKey: z.boolean().optional(),
    })
    .superRefine(({ image, keys, noKey }, context) => {
      // An image that takes keys needs some, or the choice to send none.
      if (noKey || !images.find(({ name }) => name === image)?.takesKeys) return;
      const { error } = parseSshKeys(keys ?? '');
      if (error) context.addIssue({ code: 'custom', path: ['keys'], message: error });
    });

// A private key leaves the field before anything reads it. React's change event
// reaches the capture handler first, then Form.Textarea, and only then Conform,
// which reads the field from a listener on the document.
function KeysField() {
  const [removed, setRemoved] = useState(false);
  // Only "add a key" is hidden: public keys that stay can still be wrong together.
  const [empty, setEmpty] = useState(false);
  const noKey = Form.useWatch<boolean | string>('noKey');
  const check = ({ currentTarget: field }: FormEvent<HTMLTextAreaElement>) => {
    if (holdsPrivateKey(field.value)) {
      field.value = publicKeys(field.value.split(/\r\n|\r|\n/)).join('\n');
      setRemoved(true);
    } else if (field.value.trim()) setRemoved(false);
    setEmpty(!field.value.trim());
  };
  return (
    <div className="space-y-2">
      <div className={noKey ? 'hidden' : undefined}>
        <Form.Field name="keys" label={WORDS.keys} description={WORDS.keysHint} required showErrors={!(removed && empty)}>
          <Form.Textarea rows={3} placeholder={WORDS.keysPlaceholder} className="font-mono text-xs break-all" onChangeCapture={check} />
        </Form.Field>
      </div>
      <Form.Field name="noKey">
        <Form.Checkbox label={WORDS.noKey} />
      </Form.Field>
      {removed && !noKey && (
        <Alert variant="destructive" data-testid="fleet-plugin-private-key">
          <AlertDescription className="text-inherit">{INSTALL_WORDS.keys.private}</AlertDescription>
        </Alert>
      )}
    </div>
  );
}

/** The keys field for an image that takes keys; one plain line for one that takes none. */
function Keys({ images }: { images: OsImage[] }) {
  const image = Form.useWatch<string>('image');
  const chosen = images.find(({ name }) => name === image);
  if (!chosen || chosen.takesKeys) return <KeysField />;
  return (
    <div className="flex flex-col gap-2" data-testid="fleet-plugin-no-keys">
      <span className="text-foreground/80 text-xs font-semibold">{WORDS.keys}</span>
      <span className="text-muted-foreground inline-flex items-center gap-1.5 text-sm">
        <MinusIcon size={14} aria-hidden />
        {WORDS.takesNoKeys(chosen.label)}
      </span>
    </div>
  );
}

function Line({ icon: Icon, warn, children }: { icon: LucideIcon; warn?: boolean; children: ReactNode }) {
  return (
    <li className={`flex items-start gap-2 text-sm ${warn ? 'fleet-warn' : 'text-muted-foreground'}`}>
      <Icon size={16} aria-hidden className="mt-0.5 shrink-0" />
      <span>{children}</span>
    </li>
  );
}

/** One line for what happens to the boot disk, amber when something there is erased; then the other drives and power. */
function PlanLines({ plan }: { plan: InstallPlan }) {
  const size = plan.boot?.size;
  const disk = [size, plan.boot?.type].filter(Boolean).join(' ') || undefined;
  const replaces = plan.replaces && WORDS.replacesWhat(plan.replaces.label, plan.replaces.build);
  const text =
    plan.mode === 'unknown' || (plan.mode === 'replace' && !replaces)
      ? WORDS.diskUnknown(size)
      : plan.mode === 'replace'
        ? WORDS.diskReplaces(replaces!, size)
        : WORDS.diskFirst(disk);
  const warn = plan.mode !== 'first';
  return (
    <ul className="m-0 flex list-none flex-col gap-1.5 p-0" data-testid="fleet-plugin-install-plan">
      <Line icon={warn ? TriangleAlertIcon : HardDriveIcon} warn={warn}>
        <span data-testid="fleet-plugin-install-disk" data-warn={warn || undefined}>
          {text}
        </span>
      </Line>
      {plan.otherDrives && <Line icon={HardDriveIcon}>{WORDS.otherDrives}</Line>}
      {plan.powersOn && <Line icon={PowerIcon}>{WORDS.powersOn}</Line>}
    </ul>
  );
}

function InstallForm({
  request,
  open,
  images,
  known,
  imagesFailed,
  onRetryImages,
  onClose,
}: {
  request: InstallRequest;
  /** False while the dialog closes, when the form is still there. */
  open: boolean;
  /** The images that can be installed. */
  images: OsImage[];
  /** Every image the project lists, offered or not, for their labels. */
  known: OsImage[];
  imagesFailed: boolean;
  onRetryImages: () => void;
  onClose: () => void;
}) {
  const { projectId } = useParams<{ projectId: string }>();
  const { machineName } = request;
  const mutation = useCreateInstall(projectId);
  const readMachine = useReadMachine(projectId);
  const readInstalls = useReadInstalls(projectId);
  const [error, setError] = useState<string>();
  // One request at a time: a second click waits for the first answer.
  const [busy, setBusy] = useState(false);
  const sending = useRef(false);
  const stillOpen = useRef(open);
  useEffect(() => {
    stillOpen.current = open;
    return () => {
      stillOpen.current = false;
    };
  }, [open]);
  const [schema] = useState(() => formSchema(images));
  const [defaultValues] = useState(() => ({
    image: images.find(({ name }) => name === request.image)?.name ?? (images.length === 1 ? images[0].name : undefined),
    keys: reusableKeys(request.keys).join('\n'),
  }));
  const label = ({ name, label: text, build }: OsImage) =>
    images.filter((image) => image.label === text).length > 1 ? WORDS.imageBuild(text, build ?? name) : text;
  const imageLabel = (name: string) => known.find((image) => image.name === name)?.label ?? name;

  const done = (input: CreateInstallInput) => {
    toast.success(WORDS.requested(imageLabel(input.image), machineName));
    onClose();
  };
  // What the dialog was opened for is gone: say so where it can be read once it closes.
  const gone = (message: string) => {
    toast.error(message);
    onClose();
  };

  // The command line's checks, made again on what the API says now. The
  // request names the machine and can't name its UID, and the page reads
  // the machine only every few seconds: another machine may have taken the
  // name, and this would erase its disk.
  const send = async (input: CreateInstallInput) => {
    const [machine, installs] = await Promise.all([readMachine(machineName), readInstalls()]).catch(() => []);
    // Closed during the read, so the customer no longer asks for this.
    if (!stillOpen.current) return;
    if (!machine?.uid || !installs || !request.machineUID) return setError(ERRORS.unchecked);
    // Sent before, and its answer lost.
    const earlier = installs.find(({ name }) => name === input.name);
    if (earlier) return sameRequest(earlier.raw, input) ? done(input) : setError(ERRORS.nameTaken);
    if (machine.uid !== request.machineUID) return gone(ERRORS.replaced(machineName));
    // Fleet refuses an install asked for during a release. A machine that lost
    // its server or runs an existing system can't take one either.
    if (!canInstall(machine)) return gone(ERRORS.unavailable(machineName));
    if (!samePredecessor(predecessorOf(machine), input.predecessor) || machine.os?.state !== request.osState) return gone(ERRORS.changed(machineName));
    // Fleet would queue it behind the other, which the customer didn't ask for.
    const other = unfinishedInstall(machine, installs);
    if (other) return setError(ERRORS.unfinished(imageLabel(other.image)));
    try {
      await mutation.mutateAsync(input);
      if (stillOpen.current) done(input);
    } catch (failure) {
      // createInstall's errors hold only our words.
      setError((failure as ApiError).message);
    }
  };

  const submit = async ({ image: name, keys: text, noKey }: z.infer<typeof schema>) => {
    if (sending.current) return;
    const image = images.find((i) => i.name === name);
    // Withdrawn while the dialog was open.
    if (!image) return setError(WORDS.chooseImage);
    const parsed = image.takesKeys && !noKey ? parseSshKeys(text ?? '') : { keys: [] };
    if (!parsed.keys) return;
    setError(undefined);
    sending.current = true;
    setBusy(true);
    try {
      await send({ name: request.name, machineName, image: name, keys: parsed.keys, predecessor: request.predecessor });
    } finally {
      sending.current = false;
      setBusy(false);
    }
  };

  const reinstall = request.plan.mode !== 'first';
  const submitLabel = request.action === 'retry' ? INSTALL_WORDS.actions.retry : reinstall ? INSTALL_WORDS.actions.reinstall : WORDS.submit;
  return (
    <Form.Root schema={schema} defaultValues={defaultValues} onSubmit={submit} mode="onBlur" className="flex min-h-0 flex-col space-y-0">
      <Dialog.Header title={reinstall ? WORDS.reinstallTitle(machineName) : WORDS.title} onClose={onClose} className="border-b" />
      <Dialog.Body>
        <div className="space-y-5 px-5" data-testid="fleet-plugin-install-form">
          <Form.Field name="image" label={WORDS.image} required>
            {images.length > 0 ? (
              <Form.Select placeholder={WORDS.chooseImage}>
                {images.map((image) => (
                  <Form.SelectItem key={image.name} value={image.name}>
                    {label(image)}
                  </Form.SelectItem>
                ))}
              </Form.Select>
            ) : imagesFailed ? (
              <span className="flex flex-wrap items-center gap-3">
                <Text as="span" textColor="muted">
                  {WORDS.imagesFailed}
                </Text>
                <Button type="secondary" theme="outline" size="xs" htmlType="button" onClick={onRetryImages}>
                  {INSTALL_WORDS.retry}
                </Button>
              </span>
            ) : (
              <Text as="p" textColor="muted">
                {WORDS.noImages}
              </Text>
            )}
          </Form.Field>
          <Keys images={images} />
          <PlanLines plan={request.plan} />
          {error && (
            <Alert variant="destructive" data-testid="fleet-plugin-install-error">
              <AlertDescription className="text-inherit">{error}</AlertDescription>
            </Alert>
          )}
        </div>
      </Dialog.Body>
      <Dialog.Footer className="border-t">
        <Form.Button type="quaternary" theme="outline" onClick={onClose}>
          {WORDS.cancel}
        </Form.Button>
        <Form.Submit
          type={reinstall ? 'danger' : 'primary'}
          disabled={images.length === 0 || busy}
          loading={busy}
          loadingText={WORDS.submitting}
          data-testid="fleet-plugin-install-submit">
          {submitLabel}
        </Form.Submit>
      </Dialog.Footer>
    </Form.Root>
  );
}

// The same dialog installs, reinstalls and tries again; each creates a new
// Installation. It is built from Dialog and Form.Root because Form.Dialog
// cannot turn its submit button off, which a project without images and a
// request in flight need. Its warning is the disk line and the danger button;
// there is no name to type.
export function InstallDialog({
  request,
  open,
  onOpenChange,
}: {
  request?: InstallRequest;
  open: boolean;
  onOpenChange: (open: boolean) => void;
}) {
  const { projectId } = useParams<{ projectId: string }>();
  const { data, isLoading, error, refetch } = useImages(projectId);
  const close = () => onOpenChange(false);
  const title = request && request.plan.mode !== 'first' ? WORDS.reinstallTitle(request.machineName) : WORDS.title;
  return (
    <Dialog open={open && !!request} onOpenChange={onOpenChange}>
      <Dialog.Content className="w-full focus:ring-0 focus:outline-none sm:max-w-xl">
        {isLoading || !request ? (
          <>
            <Dialog.Header title={title} onClose={close} className="border-b" />
            <Dialog.Body className="px-5">
              <Skeleton className="h-9 w-full" aria-label={WORDS.imagesLoading} />
            </Dialog.Body>
          </>
        ) : (
          <ConformAdapter>
            <InstallForm
              key={request.id}
              request={request}
              open={open}
              images={(data ?? []).filter((image) => image.offered)}
              known={data ?? []}
              imagesFailed={!!error && !data}
              onRetryImages={() => void refetch()}
              onClose={close}
            />
          </ConformAdapter>
        )}
      </Dialog.Content>
    </Dialog>
  );
}
