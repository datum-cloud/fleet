// Shared by ui/consumer and ui/provider. Keep this directory free of package
// imports: each plugin has its own node_modules, and a bare import here would
// not resolve from either.
//
// Wire shapes of the metal.datumapis.com/v1alpha1 Installation and
// MachineImage as a consumer project reads them, transcribed by hand from
// internal/api/v1alpha1/types.go and config/base/crd/metal.datumapis.com.yaml.
//
// NOT IN THE LIVE API YET: an Installation's spec.sshAuthorizedKeys,
// status.login and status.disk, and a MachineImage's
// status.resolved.loginUser. The names and values below are assumed until the
// CRD carries them; change them here only.

import type { Condition } from './conditions';
import type { LocalReference, ObjectMeta, TypedLocalReference } from './fleet-api';

export type InstallationPhase = 'Pending' | 'Installing' | 'Ready' | 'Failed';

export type ExpectedPredecessor = { type: 'None' } | { type: 'Installation'; name: string };

/** What an ended install did to the disk. Not in the live API yet. */
export const INSTALLATION_DISK = {
  unchanged: 'Unchanged',
  mayHaveChanged: 'MayHaveChanged',
  installed: 'Installed',
} as const;

export interface InstallationSpec {
  machineRef: LocalReference;
  imageRef: LocalReference;
  expectedPredecessor: ExpectedPredecessor;
  /** OpenSSH public keys, one per entry. Not in the live API yet. */
  sshAuthorizedKeys?: string[];
}

/** One install request. Its spec never changes, and Ready and Failed are final. */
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
    resolvedImage?: { name: string; digest: string };
    completedAt?: string;
    /** How to sign in to the installed system. Not in the live API yet. */
    login?: { user?: string; address?: string };
    /** One of INSTALLATION_DISK. Not in the live API yet. */
    disk?: string;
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
  architecture: string;
  firmwareModes?: string[];
  bootstrapFormats?: string[];
  /** The user who gets the SSH keys. An image without one takes no keys. Not in the live API yet. */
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
