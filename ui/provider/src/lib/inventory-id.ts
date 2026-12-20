// Inventory resource names: ten characters of lowercase Crockford base32
// (no i, l, o or u), starting with a letter so that YAML never reads one as a
// number. See docs/enhancements/inventory-names.
/** Lowercase Crockford base32. */
export const CROCKFORD = '0123456789abcdefghjkmnpqrstvwxyz';
const ALPHABET = CROCKFORD;
const LETTERS = ALPHABET.slice(10);
const LENGTH = 10;

const pick = (alphabet: string): string => {
  // Bytes past the last whole multiple would favour the first characters.
  const limit = 256 - (256 % alphabet.length);
  for (;;) {
    const [byte] = crypto.getRandomValues(new Uint8Array(1));
    if (byte < limit) return alphabet[byte % alphabet.length];
  }
};

/** A new random resource name for an inventory record. */
export const newInventoryID = () => pick(LETTERS) + Array.from({ length: LENGTH - 1 }, () => pick(ALPHABET)).join('');

/** Whether a resource name has the form of an inventory ID. */
export const isInventoryID = (name: string) => /^[a-hjkmnp-tv-z][0-9a-hjkmnp-tv-z]{9}$/.test(name);
