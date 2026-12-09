import { describe, expect, it } from 'vitest';
import { catalogRedirect, profilesRedirect } from './redirects';

const BASE = '/plugins/metal-datumapis-com';

describe('catalogRedirect', () => {
  it.each([
    [`${BASE}/catalog`, '', `${BASE}/inventory?kind=Manufacturer`],
    [`${BASE}/catalog/`, '', `${BASE}/inventory?kind=Manufacturer`],
    [`${BASE}/catalog`, '?kind=DeviceType', `${BASE}/inventory?kind=DeviceType`],
    [`${BASE}/catalog`, '?kind=DeviceType&record=gp-24&namespace=default', `${BASE}/inventory?kind=DeviceType&record=gp-24&namespace=default`],
    [`${BASE}/catalog`, '?q=supermicro', `${BASE}/inventory?q=supermicro&kind=Manufacturer`],
  ])('sends %s%s to Hardware models on Inventory', (pathname, search, to) => {
    expect(catalogRedirect(pathname, search)).toBe(to);
  });
});

describe('profilesRedirect', () => {
  it.each([
    [`${BASE}/profiles`, '', `${BASE}/offerings?tab=profiles`],
    [`${BASE}/profiles`, '?tab=other', `${BASE}/offerings?tab=profiles`],
  ])('sends %s%s to the Hardware profiles tab on Offerings', (pathname, search, to) => {
    expect(profilesRedirect(pathname, search)).toBe(to);
  });
});
