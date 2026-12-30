// Fleet is the name of an internal service, so no customer text may use it.

import * as W from '../../shared/wording';
import { readdir, readFile } from 'node:fs/promises';
import { join } from 'node:path';
import { expect, it } from 'vitest';

/** Every text in a table. A word that takes values is called with stand-ins. */
function texts(value: unknown): string[] {
  if (typeof value === 'string') return [value];
  if (typeof value === 'function') return texts(value('1', '2', '3'));
  return value && typeof value === 'object' ? Object.values(value).flatMap(texts) : [];
}

it('has no customer word that names Fleet', () => {
  const customer = [
    W.MACHINE_WORDS,
    W.POWER_WORDS,
    W.MACHINE_STEP_WORDS,
    W.STEP_STATE_WORDS,
    W.REASON_WORDS,
    W.OS_STATE_WORDS,
    W.INSTALL_RESULT_WORDS,
    W.INSTALL_STEP_WORDS,
    W.ERASE_STEP_WORDS,
    W.DRIVE_ERASE_WORDS,
  ].flatMap((table) => Object.values(table).map((words: { customer?: string }) => words.customer));
  const page = [W.MACHINE_PAGE_WORDS, W.INSTALL_WORDS, W.LAST_INSTALL_WORDS, W.CAUSE_SIDE_WORDS, W.DISK_EFFECT_WORDS, W.STEP_WORDS, W.DRIVE_WORDS, W.POWER_READING_WORDS, W.COMMAND_WORDS];
  const all = texts([customer, page]);
  expect(all.length).toBeGreaterThan(100);
  expect(all.filter((text) => /fleet/i.test(text))).toEqual([]);
});

it('has no text in the plugin itself that names Fleet', async () => {
  const src = import.meta.dirname;
  const files = (await readdir(src, { recursive: true })).filter((name) => /\.tsx?$/.test(name) && !/\.test\.tsx?$/.test(name));
  expect(files.length).toBeGreaterThan(20);
  const found: string[] = [];
  for (const name of files) {
    const code = (await readFile(join(src, name), 'utf8')).replace(/\/\*[\s\S]*?\*\//g, '').replace(/(^|\s)\/\/.*$/gm, '');
    for (const line of code.split('\n')) if (/\bFleet\b/.test(line)) found.push(`${name}: ${line.trim()}`);
  }
  expect(found).toEqual([]);
});
