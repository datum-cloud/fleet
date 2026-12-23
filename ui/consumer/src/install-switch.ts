/**
 * Whether the page offers Install, Reinstall and Try again. Off, because the
 * API takes SSH keys only with spec.bootstrapConfigRef.name set to
 * ssh-authorized-keys, and the page does not send that yet, so every request
 * from here would be refused. Set it to true once the page sends it and the live
 * CRD has spec.sshAuthorizedKeys.
 */
export const INSTALLS_OFFERED: boolean = false;
