import { readFileSync, readdirSync, statSync } from 'node:fs';
import { join } from 'node:path';
import process from 'node:process';

const ENTRY_LIMIT_KB = 350;
const ASSETS = 'dist/assets';
const INDEX = 'dist/index.html';

function fail(message) {
  process.stderr.write(`${message}\n`);
  process.exit(1);
}

let indexHtml;
try {
  indexHtml = readFileSync(INDEX, 'utf8');
} catch {
  fail(`Could not read ${INDEX}; run "npm run build" first.`);
}

const entryMatch = /<script\b[^>]*\bsrc="([^"]+\.js)"[^>]*>/i.exec(indexHtml);
if (entryMatch === null || entryMatch[1] === undefined) {
  fail(`Could not find the entry script in ${INDEX}.`);
}

const entryFile = entryMatch[1].replace(/^\//, '');
const chunks = readdirSync(ASSETS)
  .filter((name) => name.endsWith('.js'))
  .map((name) => {
    const path = join(ASSETS, name);
    const bytes = statSync(path).size;
    return { name, bytes, kb: bytes / 1024 };
  })
  .sort((left, right) => right.bytes - left.bytes);

const entry = chunks.find((chunk) => `assets/${chunk.name}` === entryFile);
if (entry === undefined) {
  fail(`Entry script ${entryFile} was not found in ${ASSETS}.`);
}

process.stdout.write(`Entry chunk: ${entry.name} ${entry.kb.toFixed(2)} kB\n`);
process.stdout.write('JavaScript chunks (minified):\n');
for (const chunk of chunks) {
  process.stdout.write(`  ${chunk.name.padEnd(44)} ${chunk.kb.toFixed(2)} kB\n`);
}

if (entry.kb > ENTRY_LIMIT_KB) {
  fail(`Entry chunk is ${entry.kb.toFixed(2)} kB, over the ${ENTRY_LIMIT_KB} kB limit.`);
}

process.stdout.write(`Entry chunk is under the ${ENTRY_LIMIT_KB} kB limit.\n`);
