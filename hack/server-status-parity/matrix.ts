// Writes the Servers page's capacity state for every combination of the
// conditions, sale settings and reservation the capacity projector and staff
// can produce, so internal/serverstatus can prove its port reads the same.
// Regenerate with:
//   node hack/server-status-parity/matrix.ts > internal/serverstatus/testdata/ui-parity.json
// Node strips the types; capacity-state.ts has no imports.
import { capacityState, type CapacityConditionInput } from '../../ui/provider/src/lib/capacity-state.ts';

const C = (state: 'True' | 'False' | 'Unknown', reason?: string, message?: string): CapacityConditionInput => ({ state, reason, message });
const prepared = [C('True', 'Commissioned'), ...['DeviceUnidentified', 'DeviceReplaced', 'NotCommissioned', 'CommissioningFailed', 'NoCurrentPlan', 'PlanAmbiguous', 'PlanChanged', 'Unworded'].map((r) => C('False', r)), C('Unknown'), undefined];
const healthy = [C('True', 'EvidenceCurrent'), C('False', 'DiscoveryNotCurrent'), C('False', 'IdentityChanged'), C('False', 'NotPrepared'), C('False', 'Unworded'), C('Unknown'), undefined];
const available = [
  C('True', 'Available'),
  ...['CustodyMissing', 'AllocationDisabled', 'DeviceNotActive', 'IdentityConflict', 'CleaningPolicyUnresolved', 'NotHealthy', 'Unworded'].map((r) => C('False', r)),
  ...['Allocation', 'Release', 'Service', 'Retired', 'None', 'Other'].map((h) => C('False', 'Held', `the holder is ${h}`)),
  C('Unknown', 'CleaningPolicyUnknown'),
  C('Unknown'),
  undefined,
];
// One letter per combination, in loop order: prepared, healthy, available,
// then allocation policy (Enabled, Disabled), Location (set, unset) and
// reservation (none, a project). The Go test walks the same loops.
const keys: string[] = [];
let states = '';
for (const p of prepared) for (const h of healthy) for (const a of available)
  for (const allocationPolicy of ['Enabled', 'Disabled']) for (const location of ['example-location', undefined]) for (const reservedFor of [undefined, 'example-project']) {
    const key = capacityState({ prepared: p, healthy: h, available: a, allocationPolicy, location, reservedFor }).key;
    if (!keys.includes(key)) keys.push(key);
    states += String.fromCharCode(97 + keys.indexOf(key));
  }
const table = (list: (CapacityConditionInput | undefined)[]) => list.map((c) => c ?? null);
console.log(JSON.stringify({ prepared: table(prepared), healthy: table(healthy), available: table(available), keys, states }));
