import { comparedSystem } from '../../lib/device-discovery';
import { deviceCatalog, deviceModelLabel } from '../../lib/hardware-catalog';
import type { RawDevice } from '../../inventory';
import type { DetailHelpers } from '../inventory-record-detail';
import { SiteSection } from '../site-page';
import { cardId, Facts, or, W, type CardScope } from './shared';

export function IdentityCard({ device, helpers, scope = 'server' }: { device: RawDevice; helpers: DetailHelpers; scope?: CardScope }) {
  const I = W.identity;
  const identity = device.spec.identity;
  const catalog = deviceCatalog(device, helpers.inventory);
  const system = comparedSystem(device);
  return <SiteSection id={cardId(scope, 'identity')} title={I.title} testId={`fleet-plugin-${scope}-identity`}>
    <Facts rows={[
      { label: I.model, value: catalog ? helpers.reference('DeviceType', device.metadata.namespace, catalog.model.metadata.name)
        : <span title={device.spec.deviceTypeRef ? I.catalogUnavailable : I.observation}>{deviceModelLabel(device, helpers.inventory)}</span> },
      { label: I.manufacturer, value: or(identity.manufacturer ?? system?.manufacturer) },
      { label: I.serial, value: or(identity.serial && <span className="tabular-nums">{identity.serial}</span>) },
      { label: I.assetTag, value: or(device.spec.assetTag) },
      { label: I.systemUUID, value: or(identity.systemUUID && <code className="break-all text-xs">{identity.systemUUID}</code>) },
    ]} />
  </SiteSection>;
}
