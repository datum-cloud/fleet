/**
 * Whether the page offers Install, Reinstall and Try again. Set it to
 * true only once production and staging both run a CRD and a manager that
 * include #881 (SSH keys on an Installation) and #892 (private keys refused).
 * An API or manager without #881 refuses every install from here.
 */
export const INSTALLS_OFFERED: boolean = false;
