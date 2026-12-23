import type { PhysicalRecord } from '../../../shared/fleet-api';
import { ApiError, PROVIDER_PROJECT, proxyFetch } from './api';
import { fleetRefusal } from './failure';
import { INVENTORY_FIELD_MANAGER, selfSubjectAllowed } from './inventory-management';
import type { InventoryOperation } from './inventory-operation';
import { readInventoryReference } from './inventory-read-access';
import { INVENTORY_NAMESPACE, inInventoryNamespace } from './inventory-namespace';
import { InventoryValidationError } from './inventory-hardware';

/** A declared GPU complement: `DeviceType.spec.hardware.gpus`. */
export interface ModelGPUs { count: number; model?: string }

/**
 * `DeviceType.spec.hardware`: what staff declare the model to be. It is
 * declared, never observed, and for display only.
 */
export interface ModelHardware { family?: string; cpuSockets?: number; gpus?: ModelGPUs }

/** A DeviceType as this module reads it. */
export type ModelRecord = PhysicalRecord & { spec: PhysicalRecord['spec'] & { hardware?: ModelHardware } };

export const modelHardware = (model: PhysicalRecord | undefined): ModelHardware | undefined => (model as ModelRecord | undefined)?.spec.hardware;

/** The declared parts, without height: family, GPUs, CPUs. Unknown parts are left out. */
export function modelHardwareParts(hardware: ModelHardware | undefined): string[] {
  if (!hardware) return [];
  return [
    hardware.family?.trim(),
    hardware.gpus?.count ? `${hardware.gpus.count}× ${hardware.gpus.model?.trim() || 'GPU'}` : undefined,
    hardware.cpuSockets ? `${hardware.cpuSockets}× CPU` : undefined,
  ].filter((part): part is string => !!part);
}

/**
 * One line such as "GPU 8-way · 8× B200 · 2× CPU · 8U" for a DeviceType's
 * declared hardware, with its recorded height. Undefined when nothing is
 * declared; a height alone is not a declaration.
 */
export function modelHardwareSummary(deviceType: PhysicalRecord | undefined): string | undefined {
  const parts = modelHardwareParts(modelHardware(deviceType));
  if (!parts.length) return undefined;
  const height = deviceType?.spec.modelShape?.heightUnits;
  return [...parts, ...height ? [`${height}U`] : []].join(' · ');
}

export interface ModelHardwareFields { family: string; cpuSockets: string; gpuCount: string; gpuModel: string }

export function modelHardwareFields(hardware?: ModelHardware): ModelHardwareFields {
  return { family: hardware?.family ?? '', cpuSockets: hardware?.cpuSockets?.toString() ?? '', gpuCount: hardware?.gpus?.count.toString() ?? '', gpuModel: hardware?.gpus?.model ?? '' };
}

/** The `spec.hardware` the fields declare, or undefined to clear it. Bounds match the CRD. */
export function modelHardwarePayload(fields: ModelHardwareFields): ModelHardware | undefined {
  const invalid = (message: string): never => { throw new InventoryValidationError(422, message); };
  const whole = (value: string, max: number, message: string) => {
    if (!value.trim()) return undefined;
    const number = Number(value);
    return Number.isInteger(number) && number >= 1 && number <= max ? number : invalid(message);
  };
  const family = fields.family.trim();
  const gpuModel = fields.gpuModel.trim();
  // The CRD counts characters, not UTF-16 units.
  if ([...family].length > 32) invalid('Family is at most 32 characters.');
  if ([...gpuModel].length > 63) invalid('GPU model is at most 63 characters.');
  const cpuSockets = whole(fields.cpuSockets, 8, 'CPU sockets must be a whole number from 1 to 8.');
  const gpuCount = whole(fields.gpuCount, 64, 'GPU count must be a whole number from 1 to 64.');
  if (gpuModel && !gpuCount) invalid('A GPU model needs a GPU count.');
  const hardware: ModelHardware = {
    ...family && { family },
    ...cpuSockets && { cpuSockets },
    ...gpuCount && { gpus: { count: gpuCount, ...gpuModel && { model: gpuModel } } },
  };
  return Object.keys(hardware).length ? hardware : undefined;
}

type ManagedField = NonNullable<PhysicalRecord['metadata']['managedFields']>[number];

/** Whether a managedFields entry owns spec.hardware itself: the exact path f:spec → f:hardware. */
const ownsHardware = (field: ManagedField) => {
  const spec = (field.fieldsV1 as Record<string, unknown> | undefined)?.['f:spec'];
  return !!spec && typeof spec === 'object' && Object.hasOwn(spec, 'f:hardware');
};

/**
 * Why staff may not set the model's declared hardware here, or undefined
 * when they may. Only ownership of spec.hardware itself blocks the editor:
 * an apply that omits a field it does not own leaves it in place, so a
 * GitOps or importer manager on other fields is no obstacle.
 */
export function modelHardwareBlock(model: PhysicalRecord): string | undefined {
  const { metadata } = model;
  if (model.kind !== 'DeviceType' || !inInventoryNamespace(model) || !metadata.uid || !metadata.resourceVersion || metadata.deletionTimestamp) return 'Not editable here';
  // Subresource entries, such as status, cannot own spec.
  const others = (metadata.managedFields ?? []).filter(field => field.manager !== INVENTORY_FIELD_MANAGER && !field.subresource);
  const owner = others.find(ownsHardware);
  if (owner) return `Declared hardware is managed by ${owner.manager || 'an unnamed field manager'}`;
  if (others.some(field => !field.fieldsV1)) return 'Field ownership unknown — not editable here';
  return undefined;
}

export const canEditModelHardware = (model: PhysicalRecord) => modelHardwareBlock(model) === undefined;

export async function modelHardwarePermission(namespace: string, name?: string): Promise<boolean> {
  if (namespace !== INVENTORY_NAMESPACE || import.meta.env.VITE_FLEET_FIXTURES === 'true') return false;
  return selfSubjectAllowed({ group: 'fleet.datumapis.com', version: 'v1alpha1', resource: 'devicetypes', namespace, verb: 'patch', ...(name && { name }) });
}

/** Replaces `spec.hardware` only, against the exact UID and resourceVersion the form opened on. */
export async function saveModelHardware(original: PhysicalRecord, fields: ModelHardwareFields, operation: InventoryOperation) {
  operation.assertCurrent();
  const hardware = modelHardwarePayload(fields);
  if (!canEditModelHardware(original)) throw new ApiError(409, modelHardwareBlock(original) ?? 'Not editable here');
  const namespace = original.metadata.namespace ?? '';
  const permitted = await modelHardwarePermission(namespace, original.metadata.name).catch(error => { operation.assertCurrent(); throw error; });
  operation.assertCurrent();
  if (!permitted) throw new ApiError(403, 'Management permission is required.');
  const current = await readInventoryReference<PhysicalRecord>('DeviceType', namespace, original.metadata.name, operation);
  operation.assertCurrent();
  if (current.metadata.uid !== original.metadata.uid || current.metadata.resourceVersion !== original.metadata.resourceVersion || !canEditModelHardware(current)) throw new ApiError(409, 'The model changed. Refresh and reopen the form.');
  const had = modelHardware(current) !== undefined;
  if (!hardware && !had) return current;
  const path = `/apis/fleet.datumapis.com/v1alpha1/namespaces/${encodeURIComponent(namespace)}/devicetypes/${encodeURIComponent(original.metadata.name)}?fieldManager=${INVENTORY_FIELD_MANAGER}&fieldValidation=Strict`;
  const patch = [
    { op: 'test', path: '/metadata/uid', value: original.metadata.uid },
    { op: 'test', path: '/metadata/resourceVersion', value: original.metadata.resourceVersion },
    hardware ? { op: 'add', path: '/spec/hardware', value: hardware } : { op: 'remove', path: '/spec/hardware' },
  ];
  await operation.settle();
  operation.dispatch();
  const saved = await proxyFetch<PhysicalRecord>(PROVIDER_PROJECT, path, { method: 'PATCH', contentType: 'application/json-patch+json', body: patch }).catch(error => {
    operation.assertCurrent();
    // A failed `test` answers 422, and so can admission: keep Fleet's own reason.
    if (error instanceof ApiError && error.status === 422 && !fleetRefusal(error)) throw new ApiError(409, 'Patch preconditions rejected this baseline. Reopen the form.');
    throw error;
  });
  operation.assertCurrent();
  if (saved?.metadata?.uid !== original.metadata.uid || !saved.metadata.resourceVersion || saved.metadata.resourceVersion === original.metadata.resourceVersion || JSON.stringify(modelHardwareFields(modelHardware(saved))) !== JSON.stringify(modelHardwareFields(hardware))) throw new Error('Save outcome is unknown.');
  return saved;
}
