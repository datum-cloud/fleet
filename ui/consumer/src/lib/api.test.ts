import { afterEach, describe, expect, it, vi } from 'vitest';
import { INSTALL_WORDS } from '../../../shared/wording';
import { ApiError, createInstall, restartRequest, toRawInstallation, toRawMachine } from './api';
import { FIXTURE_KEY } from './install-fixtures';

describe('toRawMachine', () => {
  it('leaves power unmanaged, so Fleet never forces a freshly installed server off', () => {
    const raw = toRawMachine({ name: 'web-2', machineClass: 'standard-metal', machineProfile: 'general-purpose-24c-128g', location: 'us-central-1' });
    expect(raw.spec).not.toHaveProperty('powerState');
    expect(raw.spec.locationRef).toEqual({ name: 'us-central-1' });
  });
});

describe('restartRequest', () => {
  it('is a new value the Machine schema accepts for each restart', () => {
    const pattern = /^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$/;
    const first = restartRequest(Date.UTC(2026, 11, 14));
    const second = restartRequest(Date.UTC(2026, 11, 14) + 1);
    expect(first).toMatch(pattern);
    expect(first.length).toBeLessThanOrEqual(63);
    expect(second).not.toBe(first);
  });
});

const INSTALL = { machineName: 'm', image: 'debian-12', keys: [FIXTURE_KEY], predecessor: { type: 'None' as const } };

describe('toRawInstallation', () => {
  const rest = { machineRef: { name: 'm' }, imageRef: { name: 'debian-12' }, expectedPredecessor: { type: 'None' } };

  it('names the SSH key bootstrap with keys', () => {
    expect(toRawInstallation(INSTALL).spec).toEqual({
      ...rest,
      bootstrapConfigRef: { name: 'ssh-authorized-keys' },
      sshAuthorizedKeys: [FIXTURE_KEY],
    });
  });

  it('sends neither field without keys', () => {
    const { spec } = toRawInstallation({ ...INSTALL, keys: [] });
    expect(spec).toEqual(rest);
    expect(Object.keys(spec)).toEqual(Object.keys(rest));
  });
});

describe('a refused install', () => {
  afterEach(() => vi.unstubAllGlobals());
  const refusal = async (status: number, message: string) => {
    vi.stubGlobal('fetch', async () => Response.json({ kind: 'Status', status: 'Failure', message }, { status }));
    return createInstall('p1', INSTALL).then(
      () => undefined,
      (error: unknown) => error as ApiError
    );
  };
  const ERRORS = INSTALL_WORDS.errors;
  const START = 'Installation.metal.datumapis.com "m-abcde" is invalid: ';
  const PRIVATE =
    'spec.sshAuthorizedKeys[0]: Forbidden: This entry holds a private key. Give the public key instead, which is usually in a file whose name ends in .pub. Replace the private key, because others may be able to read what was sent.';
  const FORMAT =
    'spec.sshAuthorizedKeys[0]: Forbidden: Give one SSH public key on one line. It starts with its type, such as ssh-ed25519, with no options before it. Certificates and DSA keys are not accepted. If you sent a private key, replace it.';

  it.each([
    ['a private key', 422, `${START}${PRIVATE}`, ERRORS.privateKey],
    ['a private key that breaks both rules', 422, `${START}[${FORMAT}, ${PRIVATE}]`, ERRORS.privateKey],
    ['a line that is no public key', 422, `${START}${FORMAT}`, ERRORS.invalidKey],
    ['too many keys', 422, `${START}spec.sshAuthorizedKeys: Too many: 6: must have at most 5 items`, ERRORS.tooManyKeys],
    ['a long key', 422, `${START}spec.sshAuthorizedKeys[1]: Too long: may not be more than 4096 bytes`, ERRORS.keyTooLong],
    ['an API without the key field', 400, 'strict decoding error: unknown field "spec.sshAuthorizedKeys"', ERRORS.keysUnsupported],
    ['an API without the bootstrap field', 400, 'strict decoding error: unknown field "spec.bootstrapConfigRef"', ERRORS.keysUnsupported],
    ['anything else', 422, `${START}spec.imageRef.name: Required value`, ERRORS.refused],
    ['too many requests', 429, 'Too many requests, please try again later.', ERRORS.refused],
    ['no permission', 403, 'installations is forbidden', ERRORS.forbidden],
    ['a gateway error', 502, 'bad gateway', ERRORS.unconfirmed],
  ])('says what %s means', async (_, status, message, words) => {
    expect(await refusal(status, message)).toMatchObject({ name: 'ApiError', status, message: words });
  });

  it('keeps nothing of a message that repeats what was sent', async () => {
    const error = await refusal(422, `${START}spec.sshAuthorizedKeys[0]: Invalid value: "FAKE-SECRET-7f3a": should match`);
    expect(error).toMatchObject({ status: 422, message: ERRORS.refused });
    expect(error?.cause).toBeUndefined();
    expect(`${error?.stack} ${JSON.stringify(error, Object.getOwnPropertyNames(error))}`).not.toContain('FAKE-SECRET');
  });
});
