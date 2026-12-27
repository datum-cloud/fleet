// Shared by ui/consumer and ui/provider. Keep this directory free of package
// imports: each plugin has its own node_modules, and a bare import here would
// not resolve from either.
//
// Wire shapes of the metal.datumapis.com/v1alpha1 Installation and
// MachineImage as a consumer project reads them, transcribed by hand from
// internal/api/v1alpha1/types.go and config/base/crd/metal.datumapis.com.yaml.

import type { Condition } from './conditions';
import type { LocalReference, ObjectMeta, TypedLocalReference } from './fleet-api';

export type InstallationPhase = 'Pending' | 'Installing' | 'Ready' | 'Failed';

/** ExistingWorkload lets an install erase a workload Fleet did not install. The portal reads it and never sends it. */
export type ExpectedPredecessor = { type: 'None' } | { type: 'Installation'; name: string } | { type: 'ExistingWorkload' };

/** What an ended install did to the disk. */
export const INSTALLATION_DISK = {
  unchanged: 'Unchanged',
  mayHaveChanged: 'MayHaveChanged',
  installed: 'Installed',
} as const;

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
    /** How to sign in to the installed system. Without an address, Fleet couldn't confirm one. */
    login?: { user?: string; address?: string };
    /** One of INSTALLATION_DISK. */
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
