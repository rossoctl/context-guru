// #828: no page text states a figure from one past deployment as the reader's own.
//
//   node --test dash/fixedfigures.test.mjs
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync, readdirSync } from 'node:fs';

const dir = new URL('./ui/', import.meta.url);
const files = ['index.html',
  ...readdirSync(dir).filter((f) => f.endsWith('.js') && f !== 'echarts.min.js'),
  ...readdirSync(new URL('./tabs/', dir)).filter((f) => f.endsWith('.js')).map((f) => 'tabs/' + f)];
const banned = ['34 of 119', '$2.42', '357 cache expiries', 'service_lo_usd', 'service_hi_usd', 'across this whole service', 'Across this service', '23.6%', 'service-wide split', '385 of 742', 'eight times the expiries', '5 of 12 accounts', 'about 15 seconds', '$0.2275', 'factor of two', 'on this service', 'on this traffic', '0.64 h', '6.56 h', '$5.27', '$53.32', '$0.0004', 'under a megabyte', 'about 90% of all', '3.4x', '21 seconds', 'a third of responses', '57% of the dollars', '92% of the removed tokens', '3-4x', '1.4-1.7x', 'dozens of times', 'about 1.6'];

for (const f of files) {
  test(f + ' carries no fixed deployment figure', () => {
    // Collapse whitespace first, so a sentence wrapped across lines still matches.
    // Lowercase it and strip the joints of string concatenation, so a phrase split across
    // literals cannot hide.
    const src = readFileSync(new URL(f, dir), 'utf8').replace(/\s+/g, ' ').toLowerCase()
      .split("' + '").join('').split('" + "').join('').split('` + `').join('');
    for (const b of banned) assert.ok(!src.includes(b.toLowerCase()), f + ' carries ' + JSON.stringify(b));
  });
}

test('the downside note keeps its words and takes its counts from the reader window', () => {
  const html = readFileSync(new URL('index.html', dir), 'utf8');
  assert.match(html, /tax on most/);
  assert.doesNotMatch(html, /ka-downside-note[^>]*>[^<]*<strong>/);
});
