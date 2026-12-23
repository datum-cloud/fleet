/**
 * Whether the page offers Install, Reinstall and Try again. Off, because the
 * API has no field for SSH keys yet and would refuse every request from here.
 * Set it to true once spec.sshAuthorizedKeys is in the live CRD.
 */
export const INSTALLS_OFFERED: boolean = false;
