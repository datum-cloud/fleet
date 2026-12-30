// The shared Machine components. Each plugin imports them from here, renders
// FLEET_SHARED_CSS once, and resolves their package imports through
// ../vite-shared-packages.ts.

export { CommandSnippet } from './command-snippet';
export { CopyButton } from './copy-button';
export { DriveRow } from './drive-row';
export { OperationOutcome } from './operation-outcome';
export { OutcomeFacts } from './outcome-facts';
export { OperationSteps, stepsProps, type OperationStep, type OperationStepsProps } from './operation-steps';
export { LastInstall, OsStatus, osStatusText } from './os-status';
export { PortRow } from './port-row';
export { PowerReading } from './power-reading';
export { FLEET_SHARED_CSS } from './styles';
export { TipContent } from './tip';
export { useNow, When } from './when';
