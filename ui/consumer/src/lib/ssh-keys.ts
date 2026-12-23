import { INSTALL_WORDS } from '../../../shared/wording';

export const MAX_SSH_KEYS = 5;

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

// PEM and OpenSSH private keys, PuTTY key files, and an OpenSSH private key
// pasted without its first line.
const PRIVATE_KEY = /PRIVATE KEY|PuTTY-User-Key-File|b3BlbnNzaC1rZXktdjE/i;
const BASE64 = /^(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$/;

// What Fleet and OpenSSH accept.
const MIN_RSA_BITS = 2048;
const MAX_RSA_BITS = 16384;

const isKeyType = (word: string) =>
  Object.hasOwn(KEY_FIELDS, word) || word === 'ssh-dss' || word.endsWith('-cert-v01@openssh.com');

/** The length in bits of a big-endian number. */
function bitLength(bytes: Uint8Array): number {
  const first = bytes.findIndex((byte) => byte !== 0);
  return first === -1 ? 0 : (bytes.length - first) * 8 - (Math.clz32(bytes[first]) - 24);
}

/** The blob's fields when they are exactly those its type has, starting with the type itself. */
function keyFields(type: string, base64: string): Uint8Array[] | undefined {
  if (!base64 || !BASE64.test(base64)) return undefined;
  const bytes = Uint8Array.from(atob(base64), (c) => c.charCodeAt(0));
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
  return !type.includes('ed25519') || fields[1].length === 32 ? fields : undefined;
}

/**
 * The public keys in the text, one per line, or what is wrong with them. The
 * error never repeats what was typed: it may be a private key.
 */
export function parseSshKeys(text: string): { keys: string[]; error?: undefined } | { keys?: undefined; error: string } {
  const words = INSTALL_WORDS.keys;
  if (PRIVATE_KEY.test(text)) return { error: words.private };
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
    // The same key twice is one key.
    if (!keys.has(blob)) keys.set(blob, [type, blob, ...comment].join(' '));
  }
  if (keys.size === 0) return { error: words.none };
  if (keys.size > MAX_SSH_KEYS) return { error: words.tooMany };
  return { keys: [...keys.values()] };
}

/** The keys of an earlier install that can be offered again; anything else in its spec is left out. */
export const reusableKeys = (keys: string[]): string[] =>
  keys.flatMap((key) => parseSshKeys(key).keys ?? []).slice(0, MAX_SSH_KEYS);
