import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { parse, compileScript } from '@vue/compiler-sfc';
import ts from 'typescript';
import * as vue from 'vue';

const { descriptor } = parse(
  readFileSync(new URL('../src/components/CookieCloudSyncDialog.vue', import.meta.url), 'utf8'),
);
const compiled = ts.transpileModule(compileScript(descriptor, { id: 'cookiecloud' }).content, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
}).outputText;

async function flush() {
  for (let i = 0; i < 10; i++) {
    await Promise.resolve();
    await vue.nextTick();
  }
}

function fakeDocument(initialHidden = false) {
  let hidden = initialHidden;
  const listeners = new Set();
  return {
    get hidden() {
      return hidden;
    },
    addEventListener(name, handler) {
      if (name === 'visibilitychange') listeners.add(handler);
    },
    removeEventListener(name, handler) {
      if (name === 'visibilitychange') listeners.delete(handler);
    },
    setHidden(value) {
      hidden = value;
      for (const handler of [...listeners]) handler();
    },
    listenerCount: () => listeners.size,
  };
}

async function mount(t, { states = [], hidden = false } = {}) {
  const fixture = {
      requests: [],
      events: [],
      intervals: new Map(),
      nextInterval: 0,
      states: states.slice(),
      document: fakeDocument(hidden),
    },
    mounted = [],
    unmounted = [],
    module = { exports: {} },
    scope = vue.effectScope();
  new Function('require', 'exports', 'document', 'setInterval', 'clearInterval', compiled)(
    (name) => {
      if (name === 'vue')
        return {
          ...vue,
          onMounted: (fn) => mounted.push(fn),
          onBeforeUnmount: (fn) => unmounted.push(fn),
        };
      if (name === '../api')
        return {
          api: async (path) => {
            fixture.requests.push(path);
            if (path === '/sites/cookiecloud/sync') return { job_id: 'job-one' };
            if (path === '/jobs/job-one') {
              const next = fixture.states.shift();
              if (!next) throw new Error('unexpected job poll');
              if (next.error) throw new Error(next.error);
              return next;
            }
            throw new Error('unexpected request ' + path);
          },
          errorText: (error) => error.message,
          go() {},
          refreshSettings: async () => ({
            cookiecloud_key: 'synthetic-key',
            cookiecloud_password: 'synthetic-password',
            cookiecloud_enable_local: false,
            cookiecloud_host: 'https://cookiecloud.invalid',
            cookiecloud_interval: 60,
          }),
        };
      if (name === '../features/modal-focus')
        return { useDialogFocus: () => ({ dialog: vue.ref() }) };
      if (name === './AppIcon.vue') return { __esModule: true, default: { name: 'AppIcon' } };
      throw new Error('unexpected dependency ' + name);
    },
    module.exports,
    fixture.document,
    (fn, delay) => {
      const id = ++fixture.nextInterval;
      fixture.intervals.set(id, { fn, delay });
      return id;
    },
    (id) => {
      fixture.intervals.delete(id);
    },
  );
  const app = scope.run(() =>
    module.exports.default.setup({}, { expose() {}, emit: (...args) => fixture.events.push(args) }),
  );
  const stop = () => {
    for (const fn of unmounted.splice(0)) fn();
    scope.stop();
  };
  t.after(stop);
  for (const fn of mounted) await fn();
  await flush();
  return { app, fixture, stop };
}

const jobRequests = (fixture) =>
  fixture.requests.filter((path) => path.startsWith('/jobs/')).length;

test('a hidden tab clears the CookieCloud poll interval and returning polls immediately to completion', async (t) => {
  const h = await mount(t, {
    states: [
      { job: { state: 'running' }, events: [{ message: 'first' }] },
      { job: { state: 'succeeded' }, events: [{ message: 'first' }, { message: 'second' }] },
    ],
  });
  assert.equal(h.app.configured.value, true);
  const starting = h.app.start();
  await flush();
  await starting;
  assert.equal(jobRequests(h.fixture), 1, 'start reads the job once before arming the timer');
  assert.equal(h.app.running.value, true);
  assert.equal(h.fixture.intervals.size, 1);
  assert.equal([...h.fixture.intervals.values()][0].delay, 1200);

  h.fixture.document.setHidden(true);
  assert.equal(h.fixture.intervals.size, 0, 'no 1.2s network timer remains in a hidden tab');
  h.fixture.document.setHidden(false);
  await flush();
  await flush();
  assert.equal(jobRequests(h.fixture), 2, 'showing the tab polls once immediately');
  assert.equal(h.app.job.value.job.state, 'succeeded');
  assert.equal(h.app.terminal.value, true);
  assert.equal(h.fixture.intervals.size, 0, 'a terminal job schedules no further poll');
  assert.deepEqual(h.fixture.events, [['finished']]);
  assert.equal(
    h.fixture.document.listenerCount(),
    1,
    'the dialog keeps watching visibility until close',
  );
});

test('a poll error while returning stays stopped and is not retried by later tab switches', async (t) => {
  const h = await mount(t, {
    states: [{ job: { state: 'running' } }, { error: 'job status unavailable' }],
  });
  const starting = h.app.start();
  await flush();
  await starting;
  h.fixture.document.setHidden(true);
  h.fixture.document.setHidden(false);
  await flush();
  assert.equal(h.app.error.value, 'job status unavailable');
  assert.equal(h.fixture.intervals.size, 0);
  const count = jobRequests(h.fixture);
  h.fixture.document.setHidden(true);
  h.fixture.document.setHidden(false);
  await flush();
  assert.equal(jobRequests(h.fixture), count, 'an error is not auto-retried by visibility changes');
  assert.deepEqual(h.fixture.events, []);
});

test('closing the dialog clears the poll timer and visibility listener without emitting finished', async (t) => {
  const h = await mount(t, { states: [{ job: { state: 'running' } }] });
  const starting = h.app.start();
  await flush();
  await starting;
  assert.equal(h.fixture.intervals.size, 1);
  h.app.close();
  assert.equal(h.fixture.intervals.size, 0);
  assert.deepEqual(h.fixture.events, [['close']]);
  h.fixture.document.setHidden(true);
  h.fixture.document.setHidden(false);
  await flush();
  assert.equal(h.fixture.intervals.size, 0);
  assert.equal(jobRequests(h.fixture), 1, 'closing leaves no polling behind');
  h.stop();
  assert.equal(h.fixture.document.listenerCount(), 0);
});
