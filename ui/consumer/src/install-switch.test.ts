import { INSTALLS_OFFERED } from './install-switch';
import { expect, it } from 'vitest';

// The other tests mock the switch, so they pass whatever it ships as.
it('ships with installs off', () => expect(INSTALLS_OFFERED).toBe(false));
