import { MAX_SSH_KEYS, parseSshKeys, reusableKeys } from './ssh-keys';
import { INSTALL_WORDS } from '../../../shared/wording';
import { describe, expect, it } from 'vitest';

const WORDS = INSTALL_WORDS.keys;

/** A synthetic key: length-prefixed fields filled with one byte. */
function key(type: string, ...lengths: number[]): string {
  const fields = [new TextEncoder().encode(type), ...lengths.map((length, i) => new Uint8Array(length).fill(i + 1))];
  const bytes = fields.flatMap((field) => [0, 0, field.length >> 8, field.length & 255, ...field]);
  return `${type} ${btoa(String.fromCharCode(...bytes))}`;
}
const ed25519 = (fill: number) => {
  const bytes = [0, 0, 0, 11, ...new TextEncoder().encode('ssh-ed25519'), 0, 0, 0, 32, ...new Uint8Array(32).fill(fill)];
  return `ssh-ed25519 ${btoa(String.fromCharCode(...bytes))}`;
};

describe('parseSshKeys', () => {
  it.each([
    ['ssh-ed25519', [32]],
    ['ssh-rsa', [3, 257]],
    ['ecdsa-sha2-nistp256', [8, 65]],
    ['ecdsa-sha2-nistp384', [8, 97]],
    ['ecdsa-sha2-nistp521', [8, 133]],
    ['sk-ssh-ed25519@openssh.com', [32, 4]],
    ['sk-ecdsa-sha2-nistp256@openssh.com', [8, 65, 4]],
  ])('accepts %s, with and without a comment', (type, lengths) => {
    const line = key(type, ...lengths);
    expect(parseSshKeys(line)).toEqual({ keys: [line] });
    expect(parseSshKeys(`  ${line}   alice@example.com laptop \r\n`)).toEqual({ keys: [`${line} alice@example.com laptop`] });
  });

  it('takes one to five keys, one per line, and counts a repeated key once', () => {
    const five = [1, 2, 3, 4, 5].map(ed25519);
    expect(MAX_SSH_KEYS).toBe(5);
    expect(parseSshKeys(five.join('\n\n')).keys).toEqual(five);
    expect(parseSshKeys([...five, five[0]].join('\n')).keys).toEqual(five);
    expect(parseSshKeys([...five, ed25519(6)].join('\n'))).toEqual({ error: WORDS.tooMany });
    expect(parseSshKeys(' \n ')).toEqual({ error: WORDS.none });
  });

  it.each(['no-pty', 'command="echo hi there"', 'from="192.0.2.1",no-pty'])('refuses the options prefix %s', (options) => {
    expect(parseSshKeys(`${ed25519(1)}\n${options} ${ed25519(2)}`)).toEqual({ error: WORDS.options(2) });
  });

  it.each([
    ['no key', 'ssh-ed25519'],
    ['base64 with a bad character', `${ed25519(1).slice(0, -1)}!`],
    ['a key cut short', ed25519(1).slice(0, -4)],
    ['another type inside', ed25519(1).replace('ssh-ed25519', 'ssh-rsa')],
    ['an Ed25519 key of the wrong length', key('ssh-ed25519', 31)],
    ['data after the key', key('ssh-ed25519', 32, 4)],
    ['a control character in the comment', `${ed25519(1)} a\u0085b`],
    ['a Unicode line break in the comment', `${ed25519(1)} a\u2028b`],
  ])('refuses %s', (_, line) => {
    expect(parseSshKeys(line)).toEqual({ error: WORDS.malformed(1) });
  });

  it.each([
    [2047, false],
    [2048, true],
    [16384, true],
    [16385, false],
  ])('takes an RSA key of %i bits: %s', (bits, taken) => {
    // The modulus starts with its highest bit, after the zero that keeps it positive.
    const modulus = new Uint8Array(Math.ceil(bits / 8)).fill(1);
    modulus[0] = 1 << ((bits - 1) % 8);
    const field = (bytes: ArrayLike<number>) => [0, 0, bytes.length >> 8, bytes.length & 255, ...Array.from(bytes)];
    const bytes = [...field(new TextEncoder().encode('ssh-rsa')), ...field([1, 0, 1]), ...field([0, ...modulus])];
    const line = `ssh-rsa ${btoa(String.fromCharCode(...bytes))}`;
    expect(parseSshKeys(`${ed25519(1)}\n${line}`)).toEqual(taken ? { keys: [ed25519(1), line] } : { error: WORDS.rsaSize(2) });
  });

  it.each([ed25519(2), 'laptop ssh-rsa AAAA', 'ssh-dss AAAA', 'ssh-ed25519-cert-v01@openssh.com AAAA', 'a\u00a0ssh-rsa'])(
    'refuses a second key on the line (%s)',
    (rest) => expect(parseSshKeys(`${ed25519(3)}\n${ed25519(1)} ${rest}`)).toEqual({ error: WORDS.several(2) })
  );

  it.each(['hello', 'ssh-dss AAAA', 'ssh-ed25519-cert-v01@openssh.com AAAA', '#cloud-config', 'constructor AAAA'])(
    'refuses %s as not a public key',
    (line) => expect(parseSshKeys(line)).toEqual({ error: WORDS.type(1) })
  );

  it.each([
    '-----BEGIN OPENSSH PRIVATE KEY-----\nc2VjcmV0\n-----END OPENSSH PRIVATE KEY-----',
    '-----BEGIN RSA PRIVATE KEY-----',
    'PuTTY-User-Key-File-3: ssh-ed25519',
    'b3BlbnNzaC1rZXktdjEAAAAABG5vbmU',
  ])('says so when a private key is pasted, even beside a public one, and never repeats it', (secret) => {
    expect(parseSshKeys(`${ed25519(1)}\n${secret}`)).toEqual({ error: WORDS.private });
    expect(WORDS.private).not.toContain(secret);
  });
});

it('offers only valid public keys of an earlier install again', () => {
  expect(reusableKeys([ed25519(1), 'b3BlbnNzaC1rZXktdjEAAAAABG5vbmU', 'nonsense', ed25519(2)])).toEqual([ed25519(1), ed25519(2)]);
});
