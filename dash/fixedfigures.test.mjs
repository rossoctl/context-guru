// #828: no page text states a figure from one past deployment as the reader's own.
//
//   node --test dash/fixedfigures.test.mjs
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync, readdirSync } from 'node:fs';

const dir = new URL('./ui/', import.meta.url);
const files = ['index.html', 'app.js',
  ...readdirSync(new URL('./tabs/', dir)).filter((f) => f.endsWith('.js')).map((f) => 'tabs/' + f)];
const banned = [/34 of\s+119/, /\$2\.42/, /357 cache expiries/, /service_lo_usd/, /service_hi_usd/,
  /across this whole service/i, /Across this service/, /23\.6%/,
  /service-wide split/, /385 of 742/, /eight times the expiries/, /5 of 12 accounts/,
  /about 15 seconds/, /\$0\.2275/];

for (const f of files) {
  test(f + ' carries no fixed deployment figure', () => {
    const src = readFileSync(new URL(f, dir), 'utf8');
    for (const re of banned) assert.ok(!re.test(src), f + ' matches ' + re);
  });
}

test('the downside note keeps its words and takes its counts from the reader window', () => {
  const html = readFileSync(new URL('index.html', dir), 'utf8');
  assert.match(html, /tax on most/);
  assert.doesNotMatch(html, /ka-downside-note[^>]*>[^<]*<strong>/);
});
