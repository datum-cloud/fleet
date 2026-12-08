import { Navigate, useLocation } from 'react-router';
import { profilesRedirect } from '../lib/redirects';

/** The old Profiles page: Hardware profiles are now a tab on Offerings, so its address redirects there. */
export default function MachineProfileList() {
  const { pathname, search } = useLocation();
  return <Navigate replace to={profilesRedirect(pathname, search)} />;
}
