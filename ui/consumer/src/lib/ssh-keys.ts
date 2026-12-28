import { INSTALL_WORDS } from '../../../shared/wording';

// The limits and rules are Fleet's: internal/sshkeys and the Installation CRD.
export const MAX_SSH_KEYS = 5;
const MAX_KEY_LENGTH = 4096;
const MAX_USER_DATA = 8192;

// Each public key type OpenSSH accepts, with how many length-prefixed fields
// its blob holds. DSA is left out: OpenSSH no longer accepts it.
const KEY_FIELDS: Record<string, number> = {
  'ssh-ed25519': 2,
  'ssh-rsa': 3,
  'ecdsa-sha2-nistp256': 3,
  'ecdsa-sha2-nistp384': 3,
  'ecdsa-sha2-nistp521': 3,
  'sk-ssh-ed25519@openssh.com': 3,
  'sk-ecdsa-sha2-nistp256@openssh.com': 4,
};

// What only a private key holds. On a public key line the words alone are not
// enough: its comment may say "private key laptop".
const PRIVATE_KEY = new RegExp(
  [
    // The first or last line of a PEM or SSH2 key, cut off at either end or
    // with its hyphens turned into dashes.
    String.raw`(?:\bBEGIN|\p{Pd}{2}\s*END)\s[\w\s]{0,40}PRIVATE\s*KEY`,
    String.raw`PRIVATE\s*KEY(?:\s+BLOCK)?(?:\p{Pd}{2}|\s+-{4})`,
    'PuTTY-User-Key-File',
    // How the body of every OpenSSH private key starts.
    'b3BlbnNzaC1rZXktdjE',
    // The words alone, on a line that holds no public key.
    String.raw`^(?!.*(?:ssh|ecdsa|sk)-\S+[ \t]+AAAA).*PRIVATE KEY`,
  ].join('|'),
  'imu',
);
const BASE64 = /^(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$/;

// What Fleet and OpenSSH accept.
const MIN_RSA_BITS = 2048;
const MAX_RSA_BITS = 16384;

// An uncompressed point: the byte 4, then both coordinates.
const POINT_BYTES: Record<string, number> = { nistp256: 65, nistp384: 97, nistp521: 133 };

const isKeyType = (word: string) =>
  Object.hasOwn(KEY_FIELDS, word) || word === 'ssh-dss' || word.endsWith('-cert-v01@openssh.com');

/** The length in bits of a big-endian number. */
function bitLength(bytes: Uint8Array): number {
  const first = bytes.findIndex((byte) => byte !== 0);
  return first === -1 ? 0 : (bytes.length - first) * 8 - (Math.clz32(bytes[first]) - 24);
}

/** Whether the fields after the type hold what Fleet's parser takes. Only Fleet checks that a point is on its curve. */
function fits(type: string, [, first, second]: Uint8Array[]): boolean {
  const curve = /nistp\d+/.exec(type)?.[0];
  if (curve) return new TextDecoder().decode(first) === curve && second.length === POINT_BYTES[curve] && second[0] === 4;
  if (type !== 'ssh-rsa') return first.length === 32;
  // Both numbers are signed. The exponent is odd, from 3, in at most 24 bits.
  const exponent = first.reduce((value, byte) => value * 256 + byte, 0);
  return first[0] < 128 && second[0] < 128 && exponent >= 3 && exponent < 2 ** 24 && exponent % 2 === 1;
}

/** The blob's fields when they are exactly those its type has, starting with the type itself. */
function keyFields(type: string, base64: string): Uint8Array[] | undefined {
  if (!base64 || !BASE64.test(base64)) return undefined;
  const decoded = atob(base64);
  // Fleet refuses bits left over after the last byte.
  if (btoa(decoded) !== base64) return undefined;
  const bytes = Uint8Array.from(decoded, (c) => c.charCodeAt(0));
  const view = new DataView(bytes.buffer);
  const fields: Uint8Array[] = [];
  let at = 0;
  while (at < bytes.length) {
    if (at + 4 > bytes.length) return undefined;
    const end = at + 4 + view.getUint32(at);
    if (end > bytes.length || end === at + 4) return undefined;
    fields.push(bytes.subarray(at + 4, end));
    at = end;
  }
  if (fields.length !== KEY_FIELDS[type] || new TextDecoder().decode(fields[0]) !== type) return undefined;
  return fits(type, fields) ? fields : undefined;
}

/** The length of the first-boot data Fleet writes for the keys (UserData), which drops their comments. */
function userDataLength(keys: string[]): number {
  const lines = keys.map((key) => `    - ${key.split(' ', 2).join(' ')}\n`);
  return ['#cloud-config\nssh_authorized_keys:\n', ...lines].join('').length;
}

export const holdsPrivateKey = (text: string): boolean => PRIVATE_KEY.test(text);

/**
 * The public keys in the text, one per line, or what is wrong with them. The
 * error never repeats what was typed: it may be a private key.
 */
export function parseSshKeys(text: string): { keys: string[]; error?: undefined } | { keys?: undefined; error: string } {
  const words = INSTALL_WORDS.keys;
  if (holdsPrivateKey(text)) return { error: words.private };
  const keys = new Map<string, string>();
  for (const [index, raw] of text.split(/\r\n|\r|\n/).entries()) {
    const line = raw.trim();
    if (!line) continue;
    const [type, blob = '', ...comment] = line.split(/[ \t]+/);
    if (!Object.hasOwn(KEY_FIELDS, type)) {
      const hasOptions = Object.keys(KEY_FIELDS).some((known) => line.includes(` ${known} `));
      return { error: hasOptions ? words.options(index + 1) : words.type(index + 1) };
    }
    // A control character or Unicode line break could end the line early elsewhere.
    const fields = keyFields(type, blob);
    if (!fields || /[\p{Cc}\p{Zl}\p{Zp}]/u.test(comment.join(' '))) {
      return { error: words.malformed(index + 1) };
    }
    // Fleet drops the comment, and a key in it would be lost without a word.
    if (comment.some((part) => part.split(/\s+/).some(isKeyType))) return { error: words.several(index + 1) };
    if (type === 'ssh-rsa') {
      const bits = bitLength(fields[2]);
      if (bits < MIN_RSA_BITS || bits > MAX_RSA_BITS) return { error: words.rsaSize(index + 1) };
    }
    const key = [type, blob, ...comment].join(' ');
    if ([...key].length > MAX_KEY_LENGTH) return { error: words.tooLong(index + 1) };
    // The same key twice is one key.
    if (!keys.has(blob)) keys.set(blob, key);
  }
  if (keys.size === 0) return { error: words.none };
  if (keys.size > MAX_SSH_KEYS) return { error: words.tooMany };
  const list = [...keys.values()];
  return userDataLength(list) > MAX_USER_DATA ? { error: words.tooLongTogether } : { keys: list };
}

/** The entries that are public keys. Anything else is left out. */
export const publicKeys = (entries: string[]): string[] => entries.flatMap((entry) => parseSshKeys(entry).keys ?? []);

/** The keys of an earlier install that can be offered again. */
export const reusableKeys = (keys: string[]): string[] => publicKeys(keys).slice(0, MAX_SSH_KEYS);
