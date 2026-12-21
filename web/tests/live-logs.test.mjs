import test from 'node:test';
import assert from 'node:assert/strict';
import { appendLiveLogs, LIVE_LOG_LIMIT } from '../src/features/live-logs.ts';

const row = (id) => ({ id, message: 'entry ' + id });

test('live log bursts merge newest-first while keeping existing rows in place', () => {
  const existing = [row('c'), row('b'), row('a')];
  // SSE frames arrive oldest first.
  assert.deepEqual(
    appendLiveLogs(existing, [row('d'), row('e')]).map((entry) => entry.id),
    ['e', 'd', 'c', 'b', 'a'],
  );
  assert.deepEqual(
    existing.map((entry) => entry.id),
    ['c', 'b', 'a'],
    'input array is not mutated',
  );
});

test('live log dedupe covers loaded rows and repeats inside one burst', () => {
  const existing = [row('a'), row('b')];
  assert.deepEqual(
    appendLiveLogs(existing, [row('b'), row('c'), row('c'), row('d')]).map((entry) => entry.id),
    ['d', 'c', 'a', 'b'],
  );
  const unchanged = appendLiveLogs(existing, [row('a'), row('a')]);
  assert.equal(unchanged, existing, 'duplicates alone do not publish a new list');
  assert.equal(appendLiveLogs(existing, []), existing);
});

test('live log insert keeps the documented 2000-row cap and id-less records', () => {
  const existing = Array.from({ length: LIVE_LOG_LIMIT }, (_, index) => row('old-' + index));
  const merged = appendLiveLogs(existing, [{ message: 'no id' }, row('new')]);
  assert.equal(merged.length, 2000);
  assert.equal(merged[0].id, 'new');
  assert.equal(merged[1].message, 'no id');
  assert.equal(merged.at(-1).id, 'old-1997');
  assert.equal(
    merged.some((entry) => entry.id === 'old-1999'),
    false,
  );
});
