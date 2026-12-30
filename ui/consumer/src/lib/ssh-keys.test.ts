import { holdsPrivateKey, MAX_SSH_KEYS, parseSshKeys, publicKeys, reusableKeys } from './ssh-keys';
import { INSTALL_WORDS } from '../../../shared/wording';
import { describe, expect, it } from 'vitest';

const WORDS = INSTALL_WORDS.keys;

const encode = (type: string, ...fields: ArrayLike<number>[]) => {
  const bytes = [new TextEncoder().encode(type), ...fields].flatMap((field) => [0, 0, field.length >> 8, field.length & 255, ...Array.from(field)]);
  return `${type} ${btoa(String.fromCharCode(...bytes))}`;
};
/** A synthetic key: length-prefixed fields filled with one byte. */
const key = (type: string, ...lengths: number[]) => encode(type, ...lengths.map((length, i) => new Uint8Array(length).fill(i + 1)));
/** A synthetic ECDSA key, whose point is not on the curve. */
const ecdsa = (type: string, curve: string, length: number, first = 4, ...rest: number[][]) =>
  encode(type, new TextEncoder().encode(curve), [first, ...new Uint8Array(length - 1).fill(1)], ...rest);
/** An RSA key of exactly this size. The modulus starts with its highest bit, after the zero that keeps it positive. */
const rsa = (bits: number, exponent = [1, 0, 1]) => {
  const modulus = new Uint8Array(Math.ceil(bits / 8)).fill(1);
  modulus[0] = 1 << ((bits - 1) % 8);
  return encode('ssh-rsa', exponent, [0, ...modulus]);
};
const ed25519 = (fill: number) => {
  const bytes = [0, 0, 0, 11, ...new TextEncoder().encode('ssh-ed25519'), 0, 0, 0, 32, ...new Uint8Array(32).fill(fill)];
  return `ssh-ed25519 ${btoa(String.fromCharCode(...bytes))}`;
};

describe('parseSshKeys', () => {
  it.each([
    key('ssh-ed25519', 32),
    key('ssh-rsa', 3, 257),
    ecdsa('ecdsa-sha2-nistp256', 'nistp256', 65),
    ecdsa('ecdsa-sha2-nistp384', 'nistp384', 97),
    ecdsa('ecdsa-sha2-nistp521', 'nistp521', 133),
    key('sk-ssh-ed25519@openssh.com', 32, 4),
    ecdsa('sk-ecdsa-sha2-nistp256@openssh.com', 'nistp256', 65, 4, [1]),
  ])('accepts %s, with and without a comment', (line) => {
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
    ['base64 with bits left over', key('sk-ssh-ed25519@openssh.com', 32, 4).replace(/I=$/, 'J=')],
    ['another curve inside', ecdsa('ecdsa-sha2-nistp256', 'nistp384', 65)],
    ['a point of the wrong length', ecdsa('ecdsa-sha2-nistp256', 'nistp256', 97)],
    ['a compressed point', ecdsa('ecdsa-sha2-nistp256', 'nistp256', 65, 2)],
    ['an RSA key with an even exponent', rsa(2048, [2])],
    ['an RSA key with the exponent 1', rsa(2048, [1])],
    ['an RSA key with a long exponent', rsa(2048, [1, 0, 0, 1])],
    ['a negative RSA exponent', rsa(2048, [129])],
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
    const line = rsa(bits);
    expect(parseSshKeys(`${ed25519(1)}\n${line}`)).toEqual(taken ? { keys: [ed25519(1), line] } : { error: WORDS.rsaSize(2) });
  });

  it('tells the person to put a key broken across lines on one line', () => {
    const broken = `${ed25519(1).slice(0, 40)}\n${ed25519(1).slice(40)}`;
    expect(parseSshKeys(broken)).toEqual({ error: WORDS.malformed(1) });
    expect(WORDS.malformed(1)).toContain('whole key on one line');
  });

  it('takes an entry of 4096 characters, not bytes, and no longer one', () => {
    const start = `${ed25519(1)} `;
    // Two UTF-16 units and four bytes, but one character.
    const comment = '\u{1F511}'.repeat(4096 - start.length);
    expect(parseSshKeys(start + comment)).toEqual({ keys: [start + comment] });
    expect(parseSshKeys(`${start}${comment}x`)).toEqual({ error: WORDS.tooLong(1) });
  });

  it('refuses keys that are too long together, not counting their comments', () => {
    const large = [1, 3, 5].map((exponent) => rsa(16384, [exponent, 1]));
    const comment = 'x'.repeat(1300);
    expect(parseSshKeys(large.slice(1).map((line) => `${line} ${comment}`).join('\n')).keys).toHaveLength(2);
    expect(parseSshKeys(large.join('\n'))).toEqual({ error: WORDS.tooLongTogether });
    const five = [1, 2, 3, 4, 5].map((fill) => `${ed25519(fill)} ${'x'.repeat(4000)}`);
    expect(parseSshKeys(five.join('\n')).keys).toEqual(five);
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
    'private key laptop',
    'Private Key',
    'PRIVATE KEY laptop',
    'RSA private key - laptop',
    'private key -- laptop',
    'back-end private key',
  ])('accepts a public key with the comment "%s"', (comment) => {
    const line = `${ed25519(1)} ${comment}`;
    expect(holdsPrivateKey(line)).toBe(false);
    expect(parseSshKeys(`${line}\n${ed25519(2)}`)).toEqual({ keys: [line, ed25519(2)] });
  });

  it.each(['RSA PRIVATE KEY\nc2VjcmV0', 'c2VjcmV0\n\u2014END RSA PRIVATE KEY'])('refuses the words alone on a line with no public key: %j', (secret) => {
    for (const paste of [secret, `${ed25519(1)}\n${secret}`, `${secret}\n${ed25519(1)}`]) {
      expect(holdsPrivateKey(paste), paste).toBe(true);
      expect(parseSshKeys(paste)).toEqual({ error: WORDS.private });
    }
  });

  it('does not take the words after a public key with options for a private key', () => {
    expect(holdsPrivateKey(`no-pty ${ed25519(1)} private key laptop`)).toBe(false);
  });

  const pem = (label: string) => `-----BEGIN ${label}-----\nc2VjcmV0\n-----END ${label}-----`;
  const PEM_LABELS = ['PRIVATE KEY', 'ENCRYPTED PRIVATE KEY', 'RSA PRIVATE KEY', 'EC PRIVATE KEY', 'DSA PRIVATE KEY', 'OPENSSH PRIVATE KEY', 'PGP PRIVATE KEY BLOCK'];

  it.each([
    ...PEM_LABELS.map((label) => [label, pem(label)]),
    ['an SSH2 key', '---- BEGIN SSH2 ENCRYPTED PRIVATE KEY ----\nc2VjcmV0\n---- END SSH2 ENCRYPTED PRIVATE KEY ----'],
    ['a PEM key in lower case', pem('RSA PRIVATE KEY').toLowerCase()],
    ['a PEM key with its hyphens turned into dashes', pem('RSA PRIVATE KEY').replaceAll('-----', '\u2014\u2013')],
    ['a PEM key without its hyphens', pem('RSA PRIVATE KEY').replaceAll('-', '')],
    ['the first line of a PEM key', '-----BEGIN RSA PRIVATE KEY-----'],
    ['a PEM key without its start', 'RSA PRIVATE KEY-----\nc2VjcmV0'],
    ['an SSH2 key without its start', 'SSH2 ENCRYPTED PRIVATE KEY ----\nc2VjcmV0'],
    ['a PEM key without its first line and its end', 'c2VjcmV0\n-----END RSA PRIVATE KEY'],
    ['a PuTTY file', 'PuTTY-User-Key-File-3: ssh-ed25519\nEncryption: none\nPrivate-Lines: 1\nc2VjcmV0'],
    ['an OpenSSH key without its first line', 'b3BlbnNzaC1rZXktdjEAAAAABG5vbmU'],
  ])('says so when a private key is pasted, even beside a public one: %s', (_, secret) => {
    const joined = secret.replaceAll('\n', '');
    const spaced = secret.replaceAll('\n', ' ');
    for (const form of [secret, joined, spaced, `my key:${joined}thanks`]) {
      const pastes = [form, `${ed25519(1)}\n${form}`, `${form}\n${ed25519(1)}`, `${ed25519(1)} ${form}`, `${ed25519(1)} private key laptop\n${form}`];
      for (const paste of pastes) {
        expect(holdsPrivateKey(paste), paste).toBe(true);
        expect(parseSshKeys(paste)).toEqual({ error: WORDS.private });
      }
    }
  });
});

it('offers only valid public keys of an earlier install again', () => {
  const pem = '-----BEGIN OPENSSH PRIVATE KEY-----\nZmFrZQ\n-----END OPENSSH PRIVATE KEY-----';
  const stored = [ed25519(1), 'b3BlbnNzaC1rZXktdjEAAAAABG5vbmU', pem, `${ed25519(3)} ${pem.replaceAll('\n', ' ')}`, 'nonsense', ed25519(2)];
  expect(reusableKeys(stored)).toEqual([ed25519(1), ed25519(2)]);
});

it('keeps every public key, so none past the fifth is lost without a word', () => {
  const six = [1, 2, 3, 4, 5, 6].map(ed25519);
  expect(publicKeys([...six, 'nonsense'])).toEqual(six);
});
