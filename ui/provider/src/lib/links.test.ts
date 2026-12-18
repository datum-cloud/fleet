import { describe, expect, it } from 'vitest';
import { capacityHref, customerProjectHref, deviceHref, machineHref, machinesHref, offeringHref, profilesHref, projectHref, projectMachineHref, projectMachinesHref, unregisteredServersHref } from './links';

const BASE = '/plugins/metal-datumapis-com';

describe('view addresses', () => {
  it('keeps the plugin views under the base path', () => {
    expect(machinesHref(BASE)).toBe(`${BASE}/machines`);
    expect(projectHref(BASE, 'example-project-alpha')).toBe(`${BASE}/machines?project=example-project-alpha`);
    expect(machineHref(BASE, 'example-project-alpha', 'default', 'web-01')).toBe(`${BASE}/machines?project=example-project-alpha&namespace=default&machine=web-01`);
    expect(capacityHref(BASE, 'example-dc1-metal')).toBe(`${BASE}/servers?pool=example-dc1-metal`);
    expect(capacityHref(BASE)).toBe(`${BASE}/servers`);
    expect(deviceHref(BASE, 'default', 'example-srv-a01-01')).toBe(`${BASE}/inventory?kind=Device&record=example-srv-a01-01&namespace=default`);
    expect(offeringHref(BASE)).toBe(`${BASE}/offerings`);
    expect(offeringHref(BASE, 'gpu-metal')).toBe(`${BASE}/offerings?offering=gpu-metal`);
    expect(profilesHref(BASE)).toBe(`${BASE}/offerings?tab=profiles`);
    expect(unregisteredServersHref(BASE)).toBe(`${BASE}/inventory?kind=Device&capacity=not-capacity`);
  });

  it("addresses the staff portal's own project page outside the plugin", () => {
    expect(customerProjectHref('example-project-alpha')).toBe('/customers/projects/example-project-alpha');
    expect(customerProjectHref('a/b')).toBe('/customers/projects/a%2Fb');
  });

  it("addresses the plugin's pages on a customer project, under the same slug", () => {
    expect(projectMachinesHref(BASE, 'example-project-alpha')).toBe('/customers/projects/example-project-alpha/plugins/metal-datumapis-com');
    expect(projectMachineHref(BASE, 'example-project-alpha', 'default', 'web-01')).toBe('/customers/projects/example-project-alpha/plugins/metal-datumapis-com/default/web-01');
    expect(projectMachineHref(BASE, 'a/b', 'team a', 'web/01')).toBe('/customers/projects/a%2Fb/plugins/metal-datumapis-com/team%20a/web%2F01');
  });
});
