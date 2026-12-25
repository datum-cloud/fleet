import { canInstall, type OsImage } from '../installs';
import { useCreateInstall, useImages, useReadMachine, type ApiError } from '../lib/api';
import { holdsPrivateKey, parseSshKeys, publicKeys, reusableKeys } from '../lib/ssh-keys';
import type { ExpectedPredecessor } from '../../../shared/installation-api';
import { INSTALL_WORDS } from '../../../shared/wording';
import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { Button } from '@datum-cloud/datum-ui/button';
import { Dialog } from '@datum-cloud/datum-ui/dialog';
import { Form } from '@datum-cloud/datum-ui/form';
import { ConformAdapter } from '@datum-cloud/datum-ui/form/adapters/conform';
import { Skeleton } from '@datum-cloud/datum-ui/skeleton';
import { toast } from '@datum-cloud/datum-ui/toast';
import { Text } from '@datum-cloud/datum-ui/typography';
import { TriangleAlertIcon } from 'lucide-react';
import { useEffect, useRef, useState, type FormEvent } from 'react';
import { useParams } from 'react-router';
import { z } from 'zod';

const WORDS = INSTALL_WORDS.dialog;
const ERRORS = INSTALL_WORDS.errors;

/** What the dialog was opened for. It keeps these values however the page changes under it. */
export interface InstallRequest {
  /** New each time the dialog opens, so the form starts afresh. */
  id: number;
  machineName: string;
  machineUID?: string;
  predecessor: ExpectedPredecessor;
  /** The last install's image and keys. */
  image?: string;
  keys: string[];
}

const formSchema = (machineName: string) =>
  z.object({
    image: z.string({ error: WORDS.chooseImage }).min(1, WORDS.chooseImage),
    keys: z.string({ error: INSTALL_WORDS.keys.none }).superRefine((text, context) => {
      const { error } = parseSshKeys(text);
      if (error) context.addIssue({ code: 'custom', message: error });
    }),
    confirm: z.string({ error: WORDS.confirmMismatch }).refine((name) => name === machineName, WORDS.confirmMismatch),
  });

// A private key leaves the field before anything reads it. React's change event
// reaches the capture handler first, then Form.Textarea, and only then Conform,
// which reads the field from a listener on the document.
function KeysField() {
  const [removed, setRemoved] = useState(false);
  // Only "add a key" is hidden: public keys that stay can still be wrong together.
  const [empty, setEmpty] = useState(false);
  const check = ({ currentTarget: field }: FormEvent<HTMLTextAreaElement>) => {
    if (holdsPrivateKey(field.value)) {
      field.value = publicKeys(field.value.split(/\r\n|\r|\n/)).join('\n');
      setRemoved(true);
    } else if (field.value.trim()) setRemoved(false);
    setEmpty(!field.value.trim());
  };
  return (
    <div className="space-y-2">
      <Form.Field name="keys" label={WORDS.keys} description={WORDS.keysHint} required showErrors={!(removed && empty)}>
        <Form.Textarea
          rows={3}
          placeholder={WORDS.keysPlaceholder}
          className="font-mono text-xs break-all"
          onChangeCapture={check}
        />
      </Form.Field>
      {removed && (
        <Alert variant="destructive" data-testid="fleet-plugin-private-key">
          <AlertDescription className="text-inherit">{INSTALL_WORDS.keys.private}</AlertDescription>
        </Alert>
      )}
    </div>
  );
}

function SubmitButton({ machineName, ready }: { machineName: string; ready: boolean }) {
  const typed = Form.useWatch<string>('confirm');
  return (
    <Form.Submit type="danger" disabled={!ready || typed !== machineName} loadingText={WORDS.submitting}>
      {WORDS.submit}
    </Form.Submit>
  );
}

function InstallForm({
  request,
  open,
  images,
  imagesFailed,
  onRetryImages,
  onClose,
}: {
  request: InstallRequest;
  /** False while the dialog closes, when the form is still there. */
  open: boolean;
  /** The images that can be installed. */
  images: OsImage[];
  imagesFailed: boolean;
  onRetryImages: () => void;
  onClose: () => void;
}) {
  const { projectId } = useParams<{ projectId: string }>();
  const { machineName } = request;
  const mutation = useCreateInstall(projectId);
  const readMachine = useReadMachine(projectId);
  const [error, setError] = useState<string>();
  const stillOpen = useRef(open);
  useEffect(() => {
    stillOpen.current = open;
    return () => {
      stillOpen.current = false;
    };
  }, [open]);
  const [schema] = useState(() => formSchema(machineName));
  const [defaultValues] = useState(() => ({
    image: images.find(({ name }) => name === request.image)?.name ?? (images.length === 1 ? images[0].name : undefined),
    keys: reusableKeys(request.keys).join('\n'),
    confirm: '',
  }));
  const label = ({ name, label: text }: OsImage) =>
    images.filter((image) => image.label === text).length > 1 ? `${text} (${name})` : text;

  const submit = async ({ image: name, keys: text }: z.infer<typeof schema>) => {
    const { keys } = parseSshKeys(text);
    const image = images.find((i) => i.name === name);
    if (!keys) return;
    // Withdrawn while the dialog was open.
    if (!image) return setError(WORDS.chooseImage);
    setError(undefined);
    // The request names the machine and can't name its UID, and the page reads
    // the machine only every few seconds. So it is read once more here: another
    // machine may have taken the name, and this would erase its disk.
    const machine = await readMachine(machineName).catch(() => undefined);
    // Closed during the read, so the customer no longer asks for this.
    if (!stillOpen.current) return;
    if (!machine?.uid || !request.machineUID) return setError(ERRORS.unchecked);
    // Fleet keeps an install asked for during a release, and runs it on the next
    // machine of the name. One that lost its server or runs an existing system
    // can't take an install either.
    const refusal =
      machine.uid !== request.machineUID ? ERRORS.replaced : !canInstall(machine) ? ERRORS.unavailable : undefined;
    if (refusal) {
      // Not in the dialog, which closes: what it was opened for is gone.
      toast.error(refusal(machineName));
      return onClose();
    }
    try {
      await mutation.mutateAsync({ machineName, image: name, keys, predecessor: request.predecessor });
      toast.success(WORDS.requested(image.label, machineName));
      onClose();
    } catch (failure) {
      // createInstall's errors hold only our words.
      setError((failure as ApiError).message);
    }
  };

  return (
    <Form.Root
      schema={schema}
      defaultValues={defaultValues}
      onSubmit={submit}
      mode="onBlur"
      className="flex min-h-0 flex-col space-y-0">
      <Dialog.Header title={WORDS.title} onClose={onClose} className="border-b" />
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
                <Text as="span" textColor="muted">{WORDS.imagesFailed}</Text>
                <Button type="secondary" theme="outline" size="xs" htmlType="button" onClick={onRetryImages}>
                  {INSTALL_WORDS.retry}
                </Button>
              </span>
            ) : (
              <Text as="p" textColor="muted">{WORDS.noImages}</Text>
            )}
          </Form.Field>
          <KeysField />
          <div className="flex flex-col gap-2">
            <span className="text-foreground/80 text-xs font-semibold">{WORDS.disk}</span>
            <span className="text-sm">{WORDS.diskValue}</span>
          </div>
          <Alert variant="warning">
            <TriangleAlertIcon className="size-4" aria-hidden />
            <AlertDescription className="text-inherit">{WORDS.erased}</AlertDescription>
          </Alert>
          <Form.Field name="confirm" label={WORDS.confirm(machineName)} required>
            <Form.Input placeholder={machineName} autoComplete="off" />
          </Form.Field>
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
        <SubmitButton machineName={machineName} ready={images.length > 0} />
      </Dialog.Footer>
    </Form.Root>
  );
}

// The same dialog installs, reinstalls and tries again; each creates a new
// Installation. It is built from Dialog and Form.Root because Form.Dialog
// cannot turn its submit button off, which the typed name and a project
// without images need.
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
  return (
    <Dialog open={open && !!request} onOpenChange={onOpenChange}>
      <Dialog.Content className="w-full focus:ring-0 focus:outline-none sm:max-w-xl">
        {isLoading || !request ? (
          <>
            <Dialog.Header title={WORDS.title} onClose={close} className="border-b" />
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
