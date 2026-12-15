// Inventory categories, grouped in the category switcher as the staff rail
// groups them: Equipment, Locations, Planned and Hardware models. Hardware
// models (Manufacturers and Device types) are reference data, not installed
// equipment, but they live on the Inventory page too; the old Catalog page
// redirects here.
export const inventoryGroups = [
  { title: 'Equipment', short: 'Equipment', kinds: ['Device', 'Cable', 'PowerFeed'] },
  { title: 'Locations', short: 'Locations', kinds: ['Site', 'Facility', 'Rack'] },
  { title: 'Planned', short: 'Planned', kinds: ['DeviceClaim'] },
  { title: 'Hardware models', short: 'Models', kinds: ['Manufacturer', 'DeviceType'] },
] as const;

export function inventoryGroup(kind: string) {
  return inventoryGroups.find(group => group.kinds.some(item => item === kind)) ?? inventoryGroups[0];
}
