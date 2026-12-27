// Reads a built plugin's dist/ for the production bundle tests. The image
// serves all of dist/, so those tests must see every file in it, whatever its
// extension, and what is inside an archive.

import { readdir, readFile } from 'node:fs/promises';
import { join, relative } from 'node:path';
import { inflateRawSync } from 'node:zlib';

export interface BundleFile {
  /** The path in dist/; a file inside an archive reads `archive.zip!path`. */
  file: string;
  text: string;
}

/** The files in a zip archive, found through its central directory. */
export function unzip(zip: Buffer): BundleFile[] {
  // The end record is the last 22 bytes when the archive has no comment.
  const end = zip.lastIndexOf(Buffer.from('PK\x05\x06', 'latin1'));
  if (end === -1) throw new Error('Not a zip archive.');
  const files: BundleFile[] = [];
  let entry = zip.readUInt32LE(end + 16);
  for (let left = zip.readUInt16LE(end + 10); left > 0; left--) {
    const method = zip.readUInt16LE(entry + 10);
    const nameLength = zip.readUInt16LE(entry + 28);
    const file = zip.toString('utf8', entry + 46, entry + 46 + nameLength);
    const header = zip.readUInt32LE(entry + 42);
    const start = header + 30 + zip.readUInt16LE(header + 26) + zip.readUInt16LE(header + 28);
    const data = zip.subarray(start, start + zip.readUInt32LE(entry + 20));
    if (method !== 0 && method !== 8) throw new Error(`${file}: unknown zip compression ${method}.`);
    files.push({ file, text: (method === 8 ? inflateRawSync(data) : data).toString('utf8') });
    entry += 46 + nameLength + zip.readUInt16LE(entry + 30) + zip.readUInt16LE(entry + 32);
  }
  return files;
}

/** Every file under `dir`, with the contents of each zip archive as files of their own. */
export async function bundleFiles(dir: string): Promise<BundleFile[]> {
  const entries = (await readdir(dir, { recursive: true, withFileTypes: true })).filter((entry) => entry.isFile());
  const files = await Promise.all(
    entries.map(async (entry) => {
      const path = join(entry.parentPath, entry.name);
      const file = relative(dir, path);
      const content = await readFile(path);
      if (!file.endsWith('.zip')) return [{ file, text: content.toString('utf8') }];
      return unzip(content).map((inner) => ({ file: `${file}!${inner.file}`, text: inner.text }));
    })
  );
  return files.flat();
}
