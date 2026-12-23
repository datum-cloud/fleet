/**
 * Whether the page offers Install, Reinstall and Try again. Off, because an
 * Installation has no field for SSH keys yet, so nobody could sign in to what
 * it installs. Set it to true once spec.sshAuthorizedKeys is in the live CRD.
 */
export const INSTALLS_OFFERED: boolean = false;
