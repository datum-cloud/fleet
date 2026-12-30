// Shared by ui/consumer and ui/provider. Keep this file free of package
// imports: each plugin has its own node_modules, and a bare import here would
// not resolve from either. Only the components in ui/shared/ui import packages.
//
// Wire shapes of the metal.datumapis.com/v1alpha1 Installation and
// MachineImage as a consumer project reads them, transcribed by hand from
// internal/api/v1alpha1/types.go and config/base/crd/metal.datumapis.com.yaml.

import type { Condition } from './conditions';
import type { LocalReference, ObjectMeta, TypedLocalReference } from './fleet-api';

/** Ready, Failed and Replaced are final. Replaced: a later install succeeded, so this one's OS is no longer on the disk. */
export type InstallationPhase = 'Pending' | 'Installing' | 'Ready' | 'Failed' | 'Replaced';

/** ExistingWorkload lets an install erase a workload Fleet did not install. The portal reads it and never sends it. */
export type ExpectedPredecessor = { type: 'None' } | { type: 'Installation'; name: string } | { type: 'ExistingWorkload' };

/** What an ended install did to the disk (status.outcome.diskEffect). */
export const INSTALLATION_DISK_EFFECT = {
  nothingSent: 'NothingSent',
  unchanged: 'Unchanged',
  mayHaveChanged: 'MayHaveChanged',
  written: 'Written',
} as const;

/** How an install ended (status.outcome.result). */
export type InstallationResult = 'Installed' | 'Failed' | 'NotAccepted' | 'NotConfirmed' | 'Interrupted' | 'Cancelled';

/** The five customer steps of an install, in order. */
export type InstallationStepName = 'WaitingForSite' | 'PreparingServer' | 'StartingInstaller' | 'WritingDisk' | 'FirstBoot';

export type InstallationStepState = 'Pending' | 'Running' | 'Stopping' | 'Done' | 'Skipped' | 'Failed' | 'Cancelled' | 'Unknown';

/** The request a customer can make next. Clients fill in the Machine's state when they build it. */
export type InstallationNext =
  | 'TryAgain'
  | 'Reinstall'
  | 'ChooseImage'
  | 'FixKeys'
  | 'InstallWithoutKeys'
  | 'ReplaceWorkload'
  | 'NewMachine'
  | 'ContactSupport'
  | 'None';

/** How an Installation ended, in customer words. Written once, with the result. */
export interface InstallationOutcome {
  result: InstallationResult | (string & {});
  /** Unset on NotAccepted and Cancelled. */
  stoppedAt?: InstallationStepName | (string & {});
  /** Unset on Installed. Side is unset when it needs no explaining. */
  cause?: { reason: string; side?: 'NeedsYou' | 'ProviderSide' | (string & {}); message: string };
  /** One of INSTALLATION_DISK_EFFECT. */
  diskEffect: string;
  diskProof?: string;
  /** Offer Try again only when Safe; reason says why not, in customer words. */
  retry: { safety: 'Safe' | 'AfterFix' | 'Unsafe' | (string & {}); reason?: string };
  next: InstallationNext | (string & {});
}

/** The install's customer steps, from admission on. */
export interface InstallationProgress {
  steps: { name: InstallationStepName | (string & {}); state: InstallationStepState | (string & {}); startedAt?: string; endedAt?: string }[];
  lastReportAt?: string;
  reportExpected?: boolean;
  stepDeadline?: string;
  deadline?: string;
}

/** The one spec.bootstrapConfigRef.name Fleet takes. The CRD wants it with SSH keys, and refuses it without. */
export const SSH_KEYS_BOOTSTRAP = 'ssh-authorized-keys';

export interface InstallationSpec {
  machineRef: LocalReference;
  imageRef: LocalReference;
  expectedPredecessor: ExpectedPredecessor;
  /** Names SSH_KEYS_BOOTSTRAP when there are SSH keys, and is absent otherwise. */
  bootstrapConfigRef?: LocalReference;
  /** OpenSSH public keys, one per entry. */
  sshAuthorizedKeys?: string[];
}

/** One install request. Its spec never changes, and Ready, Failed and Replaced are final. */
export interface Installation {
  apiVersion?: string;
  kind?: string;
  metadata: ObjectMeta;
  spec: InstallationSpec;
  /** Project members can write it today (fleet#465), so nothing in it is proof. */
  status?: {
    phase?: InstallationPhase | (string & {});
    /** The Machine this is for; a Machine recreated under its name is another one. */
    machineUID?: string;
    predecessorUID?: string;
    /** The last install that may have changed the server when Fleet first saw this one, or None. */
    lastRunUID?: string;
    /** Set once a server job exists. */
    resolvedImage?: { name: string; digest: string; displayName?: string; buildDate?: string };
    /** Set on every final result, a refusal included. */
    completedAt?: string;
    outcome?: InstallationOutcome;
    progress?: InstallationProgress;
    /** Only with the phase Replaced: the later install, and when it completed. */
    replacedBy?: LocalReference;
    replacedAt?: string;
    /** How to sign in to the installed system. Without an address, Fleet couldn't confirm one. */
    login?: { user?: string; address?: string };
    /** Accepted and Ready. */
    conditions?: Condition[];
  };
}

/** The body of a create: the API server makes the name from generateName. */
export interface NewInstallation {
  apiVersion: 'metal.datumapis.com/v1alpha1';
  kind: 'Installation';
  metadata: { generateName: string; namespace: string };
  spec: InstallationSpec;
}

/** The first-boot data format an image must read to take SSH keys. */
export const BOOTSTRAP_NOCLOUD = 'NoCloud';

export interface ImageDefinition {
  family: string;
  version: string;
  /** Such as "Debian 12"; the catalog's label. */
  displayName?: string;
  /** The day the provider built the release, YYYY-MM-DD with no zone. */
  buildDate?: string;
  architecture: string;
  firmwareModes?: string[];
  bootstrapFormats?: string[];
  /** The user who gets the SSH keys. An image without one takes no keys. */
  loginUser?: string;
  digest?: string;
}

/** An image published into a consumer project: it names its source, and status shows the definition. */
export interface MachineImage {
  metadata: ObjectMeta;
  spec: { source?: { publisherRef: TypedLocalReference; name: string } };
  status?: {
    resolved?: ImageDefinition;
    /** Available: True while published, False once withdrawn. */
    conditions?: Condition[];
  };
}
