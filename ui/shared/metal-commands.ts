// Shared by ui/consumer and ui/provider. Keep this file free of package imports.
//
// The datumctl metal commands a portal shows where its own action isn't
// offered yet (#941), with the flags cmd/datumctl-metal takes. Each command
// asks for the Machine's name before it sends anything, so none passes --yes.

/** Stands for the customer's own public key file. */
export const KEY_PLACEHOLDER = '<your-key.pub>';
/** Stands for an image when the page has none to suggest. */
export const IMAGE_PLACEHOLDER = '<image>';

export interface InstallCommand {
  /** install for a disk with no OS, reinstall to replace the current installation. */
  verb: 'install' | 'reinstall';
  machine: string;
  /** The MachineImage's name; the placeholder when absent. */
  image?: string;
  /** The image takes SSH keys, so the command needs --ssh-key. */
  keys: boolean;
  /** reinstall only: the installation it replaces, so a rerun never erases a second time. */
  replaces?: string;
  /** A fixed Installation name, for a retry: without one, install finds the failed request again. */
  name?: string;
  project?: string;
}

/** datumctl metal install web-1 --image debian-12 --ssh-key <your-key.pub> --project project-a */
export function installCommand({ verb, machine, image, keys, replaces, name, project }: InstallCommand): string {
  const parts = ['datumctl metal', verb, machine, '--image', image || IMAGE_PLACEHOLDER];
  if (keys) parts.push('--ssh-key', KEY_PLACEHOLDER);
  if (verb === 'reinstall' && replaces) parts.push('--replaces', replaces);
  if (name) parts.push('--name', name);
  if (project) parts.push('--project', project);
  return parts.join(' ');
}

const NAME_LIMIT = 63;

/**
 * The first unused name of base-2, base-3 and so on, as the command line
 * names a retry. A base that is itself such a retry counts on from its own
 * base, when that name is taken too.
 */
export function retryName(failed: string, taken: Iterable<string>): string {
  const names = new Set(taken);
  const root = /^(.*)-\d+$/.exec(failed)?.[1];
  const base = root && names.has(root) ? root : failed;
  for (let n = 2; ; n++) {
    const suffix = `-${n}`;
    const name = `${base.slice(0, NAME_LIMIT - suffix.length).replace(/[-.]+$/, '')}${suffix}`;
    if (!names.has(name)) return name;
  }
}
