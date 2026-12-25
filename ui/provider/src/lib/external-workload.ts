import type { Device } from '../../../shared/fleet-api';

/** Whether staff recorded that the server runs a workload Fleet did not install; Fleet then refuses staff work on it. */
export const runsExternalWorkload = (device: Pick<Device, 'spec'>) => !!device.spec.externalWorkload && device.spec.externalWorkload.state !== 'Ended';
