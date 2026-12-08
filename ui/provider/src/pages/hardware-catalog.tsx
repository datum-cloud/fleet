import { Navigate, useLocation } from 'react-router';
import { catalogRedirect } from '../lib/redirects';

/** The old Catalog page: Hardware models now live on Inventory, so its address redirects there. */
export default function HardwareCatalog() {
  const { pathname, search } = useLocation();
  return <Navigate replace to={catalogRedirect(pathname, search)} />;
}
