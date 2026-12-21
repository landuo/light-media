import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { parse, compileScript } from '@vue/compiler-sfc';
import ts from 'typescript';
import * as vue from 'vue';
import * as liveLogs from '../src/features/live-logs.ts';
const { descriptor } = parse(
  fs.readFileSync(new URL('../src/components/Operations.vue', import.meta.url), 'utf8'),
);
const compiled = ts.transpileModule(compileScript(descriptor, { id: 'logs' }).content, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
}).outputText;
function mount(t, options = {}) {
  const requests = [],
    mounted = [];
  let unmount;
  const module = { exports: {} },
    scope = vue.effectScope();
  new Function(
    'require',
    'exports',
    'EventSource',
    'setTimeout',
    'clearTimeout',
    'document',
    compiled,
  )(
    (name) => {
      if (name === 'vue')
        return {
          ...vue,
          onMounted(fn) {
            mounted.push(fn);
          },
          onUnmounted(fn) {
            unmount = fn;
          },
        };
      if (name === '../api')
        return {
          ui: { settings: {} },
          errorText: String,
          apiURL: (path) => path,
          api: (path, body, method, signal) =>
            new Promise((resolve, reject) => requests.push({ path, signal, resolve, reject })),
        };
      if (name === '../features/live-logs') return liveLogs;
      return {};
    },
    module.exports,
    options.EventSource,
    options.setTimeout ?? ((fn, delay) => setTimeout(fn, delay)),
    options.clearTimeout ?? ((timer) => clearTimeout(timer)),
    options.document,
  );
  const app = scope.run(() =>
    module.exports.default.setup({ view: 'logs' }, { expose() {}, emit() {} }),
  );
  t.after(() => {
    unmount();
    scope.stop();
  });
  return { app, requests, unmount, mounted };
}
async function flushMicrotasks() {
  for (let i = 0; i < 10; i++) {
    await Promise.resolve();
    await vue.nextTick();
  }
}
async function initial(h) {
  const p = h.app.load();
  h.requests[0].resolve({ entries: [{ id: 'old' }], next_cursor: 'old-cursor' });
  await p;
}
test('actual logs SFC keeps latest query data and ignores old failures/loading', async (t) => {
  const { app, requests } = mount(t);
  const first = app.load();
  app.logQuery.value = 'second';
  const second = app.load();
  assert.equal(requests[0].signal.aborted, true);
  requests[0].resolve({ entries: ['old'] });
  await first;
  assert.equal(app.loading.value, true);
  requests[1].resolve({ entries: ['latest'] });
  await second;
  assert.deepEqual(app.data.value.entries, ['latest']);
  const third = app.load(),
    fourth = app.load();
  requests[2].reject(new Error('stale'));
  await third;
  assert.equal(app.error.value, '');
  assert.equal(app.loading.value, true);
  requests[3].reject(new Error('current'));
  await fourth;
  assert.match(app.error.value, /current/);
});
test('actual logs SFC aborts initial reads on unmount', async (t) => {
  const { app, requests, unmount } = mount(t);
  const p = app.load();
  unmount();
  assert.equal(requests[0].signal.aborted, true);
  requests[0].resolve({ entries: ['late'] });
  await p;
  assert.notDeepEqual(app.data.value?.entries, ['late']);
});
test('old pagination cannot append or clear loading during a replacement query', async (t) => {
  const h = mount(t);
  await initial(h);
  const { app, requests } = h;
  const more = app.moreLogs();
  app.logQuery.value = 'new';
  const changed = app.load();
  assert.equal(requests[1].signal.aborted, true);
  requests[1].resolve({ entries: [{ id: 'stale' }], next_cursor: 'stale', gap: true });
  await more;
  assert.equal(app.loading.value, true);
  requests[2].resolve({ entries: [{ id: 'new' }], next_cursor: 'new' });
  await changed;
  const next = app.moreLogs();
  requests[3].resolve({ entries: [{ id: 'new' }, { id: 'page' }], next_cursor: 'next' });
  await next;
  assert.deepEqual(app.data.value.entries, [{ id: 'new' }, { id: 'page' }]);
  assert.equal(app.data.value.next_cursor, 'next');
  assert.equal(app.logGap.value, '');
});
test('pagination cancels on unmount without changing the snapshot', async (t) => {
  const h = mount(t);
  await initial(h);
  const p = h.app.moreLogs();
  h.unmount();
  assert.equal(h.requests[1].signal.aborted, true);
  h.requests[1].resolve({ entries: [{ id: 'late' }], next_cursor: 'late' });
  await p;
  assert.deepEqual(h.app.data.value.entries, [{ id: 'old' }]);
  assert.equal(h.app.data.value.next_cursor, 'old-cursor');
});
test('draft filter changes reject pending pagination and never reuse old cursor', async (t) => {
  const h = mount(t);
  await initial(h);
  const p = h.app.moreLogs();
  h.app.logQuery.value = 'draft';
  h.requests[1].resolve({ entries: [{ id: 'obsolete' }] });
  await p;
  assert.deepEqual(h.app.data.value.entries, [{ id: 'old' }]);
  const refresh = h.app.moreLogs();
  assert.match(h.requests[2].path, /q=draft/);
  assert.doesNotMatch(h.requests[2].path, /cursor=/);
  h.requests[2].resolve({ entries: [{ id: 'draft' }] });
  await refresh;
  assert.deepEqual(h.app.data.value.entries, [{ id: 'draft' }]);
});
test('old page returning after new query completion cannot corrupt rows cursor or gap', async (t) => {
  const h = mount(t);
  await initial(h);
  const p = h.app.moreLogs();
  h.app.logQuery.value = 'new';
  const changed = h.app.load();
  h.requests[2].resolve({ entries: [{ id: 'new' }], next_cursor: 'new' });
  await changed;
  h.requests[1].resolve({ entries: [{ id: 'old-page' }], next_cursor: 'stale', gap: true });
  await p;
  assert.deepEqual(h.app.data.value.entries, [{ id: 'new' }]);
  assert.equal(h.app.data.value.next_cursor, 'new');
  assert.equal(h.app.logGap.value, '');
  assert.equal(h.app.loading.value, false);
});
test('structured log facts only supplement parts missing from the message', (t) => {
  const { app } = mount(t);
  assert.deepEqual(
    app.logFacts({
      message: '检查订阅「测试剧」：成功',
      action: '检查订阅',
      target: '测试剧',
      result: '成功',
    }),
    [],
  );
  assert.deepEqual(
    app.logFacts({
      message: '站点协议或页面结构已变化',
      action: '搜索站点资源',
      result: '失败',
    }),
    [
      { label: '操作', value: '搜索站点资源' },
      { label: '结果', value: '失败' },
    ],
  );
  assert.match(String(app.logLevelLabel('WARN')), /警告/);
});
test('log page keeps keyword as the only filter and does not render technical IDs', (t) => {
  const { app } = mount(t);
  app.logQuery.value = '  检查订阅  ';
  assert.deepEqual([...app.logParams().keys()], ['q']);
  assert.equal(app.logParams().get('q'), '检查订阅');
  app.logQuery.value = '';
  assert.deepEqual([...app.logParams().keys()], []);
  assert.equal(app.logDetails, undefined);
});

test('actual live log stream batches SSE frames, dedupes and keeps newest first within the cap', async (t) => {
  const timers = [];
  let source;
  class FakeEventSource {
    constructor(url) {
      this.url = url;
      this.listeners = {};
      this.closed = false;
      source = this;
    }
    addEventListener(name, handler) {
      this.listeners[name] = handler;
    }
    close() {
      this.closed = true;
    }
    emit(payload) {
      this.onmessage({ data: JSON.stringify(payload) });
    }
    trigger(name) {
      this.listeners[name]?.();
    }
  }
  const h = mount(t, {
    EventSource: FakeEventSource,
    setTimeout: (fn, delay) => {
      const timer = { fn, delay, active: true };
      timers.push(timer);
      return timer;
    },
    clearTimeout: (timer) => {
      if (timer) timer.active = false;
    },
  });
  const initial = h.app.load();
  h.requests[0].resolve({ entries: [{ id: 'old', time: '2026-01-01T00:00:00Z', message: 'old' }] });
  await initial;
  h.app.live.value = true;
  h.app.stream();
  assert.equal(source.url, '/logs/stream?');
  // Oldest -> newest arrival order. Duplicates are ignored across loaded rows
  // and inside the same burst.
  source.emit({ id: 'a', time: '2026-01-01T00:00:01Z', message: 'first' });
  source.emit({ id: 'a', time: '2026-01-01T00:00:02Z', message: 'repeat' });
  source.emit({ id: 'old', time: '2026-01-01T00:00:03Z', message: 'old again' });
  source.emit({ id: 'b', time: '2026-01-01T00:00:04Z', message: 'second' });
  assert.deepEqual(
    h.app.data.value.entries.map((entry) => entry.id),
    ['old'],
    'frames wait for the short flush window',
  );
  assert.equal(timers.length, 1);
  assert.equal(timers[0].delay, 80);
  timers[0].fn();
  assert.deepEqual(
    h.app.data.value.entries.map((entry) => entry.id),
    ['b', 'a', 'old'],
  );
  assert.equal(h.app.data.value.entries[0].message, 'second');

  // A later burst still prepends newest first and dedupes against the new list.
  source.emit({ id: 'c', time: '2026-01-01T00:00:05Z', message: 'third' });
  source.emit({ id: 'b', time: '2026-01-01T00:00:06Z', message: 'b repeat' });
  timers[1].fn();
  assert.deepEqual(
    h.app.data.value.entries.map((entry) => entry.id),
    ['c', 'b', 'a', 'old'],
  );
  assert.equal(timers.length, 2, 'one timer per open burst');

  // The keyword filter applies to raw frames as they arrive, as before.
  h.app.logQuery.value = 'third';
  source.emit({ id: 'd', time: '2026-01-01T00:00:07Z', message: 'other' });
  source.emit({ id: 'e', time: '2026-01-01T00:00:08Z', message: 'the third entry' });
  timers[2].fn();
  assert.deepEqual(
    h.app.data.value.entries.map((entry) => entry.id),
    ['e', 'c', 'b', 'a', 'old'],
  );

  // Gap closes the stream but keeps the rows that arrived before it.
  source.emit({ id: 'f', time: '2026-01-01T00:00:09Z', message: 'third before gap' });
  source.trigger('gap');
  assert.equal(source.closed, true);
  assert.equal(h.app.live.value, false);
  assert.match(h.app.logGap.value, /缺口/);
  assert.equal(h.app.data.value.entries[0].id, 'f');
});

test('a live stream error flushes buffered rows before it reports the disconnect', async (t) => {
  const timers = [];
  let source;
  class FakeEventSource {
    constructor() {
      source = this;
    }
    addEventListener() {}
    close() {
      this.closed = true;
    }
    emit(payload) {
      this.onmessage({ data: JSON.stringify(payload) });
    }
  }
  const h = mount(t, {
    EventSource: FakeEventSource,
    setTimeout: (fn, delay) => {
      const timer = { fn, delay };
      timers.push(timer);
      return timer;
    },
    clearTimeout: () => {},
  });
  h.app.live.value = true;
  h.app.stream();
  source.emit({ id: 'one', time: '2026-01-01T00:00:01Z', message: 'before error' });
  source.onerror();
  assert.equal(source.closed, true);
  assert.equal(h.app.live.value, false);
  assert.match(h.app.error.value, /已断开/);
  assert.deepEqual(
    h.app.data.value.entries.map((entry) => entry.id),
    ['one'],
  );
});

test('buffered live log frames cannot leak into a newly queried snapshot', async (t) => {
  const timers = [];
  let source;
  class FakeEventSource {
    constructor() {
      this.listeners = {};
      source = this;
    }
    addEventListener(name, handler) {
      this.listeners[name] = handler;
    }
    close() {}
    emit(payload) {
      this.onmessage({ data: JSON.stringify(payload) });
    }
  }
  const h = mount(t, {
    EventSource: FakeEventSource,
    setTimeout: (fn, delay) => {
      const timer = { fn, delay, active: true };
      timers.push(timer);
      return timer;
    },
    clearTimeout: (timer) => {
      if (timer) timer.active = false;
    },
  });
  const initial = h.app.load();
  h.requests[0].resolve({ entries: [{ id: 'old', time: '2026-01-01T00:00:00Z', message: 'old' }] });
  await initial;
  h.app.live.value = true;
  h.app.stream();
  source.emit({
    id: 'stale',
    time: '2026-01-01T00:00:01Z',
    message: 'arrived before the new query',
  });
  assert.equal(timers.length, 1);
  h.app.logQuery.value = 'new';
  const changed = h.app.load();
  const request = h.requests.at(-1);
  request.resolve({
    entries: [{ id: 'fresh', time: '2026-01-01T00:00:02Z', message: 'new result' }],
  });
  await changed;
  assert.deepEqual(
    h.app.data.value.entries.map((entry) => entry.id),
    ['fresh'],
  );
  assert.equal(timers[0].active, false, 'the old flush timer was cancelled');
  timers[0].fn();
  assert.deepEqual(
    h.app.data.value.entries.map((entry) => entry.id),
    ['fresh'],
  );

  // Frames arriving after the snapshot still show live.
  source.emit({ id: 'after', time: '2026-01-01T00:00:03Z', message: 'new live frame' });
  timers[1].fn();
  assert.deepEqual(
    h.app.data.value.entries.map((entry) => entry.id),
    ['after', 'fresh'],
  );
});

test('hidden tabs keep the live log stream open and defer applying its rows until visible', async (t) => {
  const timers = [];
  let source;
  const document = {
    hidden: false,
    listeners: new Set(),
    addEventListener(name, handler) {
      if (name === 'visibilitychange') this.listeners.add(handler);
    },
    removeEventListener(name, handler) {
      if (name === 'visibilitychange') this.listeners.delete(handler);
    },
    setHidden(value) {
      this.hidden = value;
      for (const handler of [...this.listeners]) handler();
    },
  };
  class FakeEventSource {
    constructor(url) {
      this.url = url;
      this.listeners = {};
      this.closed = false;
      source = this;
    }
    addEventListener(name, handler) {
      this.listeners[name] = handler;
    }
    close() {
      this.closed = true;
    }
    emit(payload) {
      this.onmessage({ data: JSON.stringify(payload) });
    }
    trigger(name) {
      this.listeners[name]?.();
    }
  }
  const h = mount(t, {
    EventSource: FakeEventSource,
    document,
    setTimeout: (fn, delay) => {
      const timer = { fn, delay, active: true };
      timers.push(timer);
      return timer;
    },
    clearTimeout: (timer) => {
      if (timer) timer.active = false;
    },
  });
  for (const callback of h.mounted) callback();
  h.requests[0].resolve({
    entries: [{ id: 'old', time: '2026-01-01T00:00:00Z', message: 'old' }],
  });
  await flushMicrotasks();
  h.app.live.value = true;
  h.app.stream();
  source.emit({ id: 'a', time: '2026-01-01T00:00:01Z', message: 'a' });
  assert.equal(timers.length, 1, 'visible frames keep the 80ms flush window');

  document.setHidden(true);
  assert.equal(timers[0].active, false, 'hiding cancels the pending render timer');
  source.emit({ id: 'b', time: '2026-01-01T00:00:02Z', message: 'b' });
  assert.equal(timers.length, 1, 'no flush timer is armed while hidden');
  assert.deepEqual(
    h.app.data.value.entries.map((entry) => entry.id),
    ['old'],
    'received rows wait for visibility instead of rendering hidden',
  );
  assert.equal(source.closed, false, 'the stream stays connected so gap detection is unchanged');

  document.setHidden(false);
  assert.deepEqual(
    h.app.data.value.entries.map((entry) => entry.id),
    ['b', 'a', 'old'],
    'returning applies the deferred burst once, newest first',
  );
  assert.equal(timers.length, 1);

  // A gap while hidden still records the gap and stops following; rows
  // received before it appear when the tab returns.
  document.setHidden(true);
  source.emit({ id: 'c', time: '2026-01-01T00:00:03Z', message: 'c' });
  source.trigger('gap');
  assert.equal(h.app.live.value, false);
  assert.match(h.app.logGap.value, /缺口/);
  assert.equal(source.closed, true);
  assert.deepEqual(
    h.app.data.value.entries.map((entry) => entry.id),
    ['b', 'a', 'old'],
  );
  document.setHidden(false);
  assert.deepEqual(
    h.app.data.value.entries.map((entry) => entry.id),
    ['c', 'b', 'a', 'old'],
  );
});

test('hidden live log buffering retains only the newest 2000-row window', async (t) => {
  let source;
  const document = {
    hidden: false,
    listeners: new Set(),
    addEventListener(name, handler) {
      if (name === 'visibilitychange') this.listeners.add(handler);
    },
    removeEventListener(name, handler) {
      if (name === 'visibilitychange') this.listeners.delete(handler);
    },
    setHidden(value) {
      this.hidden = value;
      for (const handler of [...this.listeners]) handler();
    },
  };
  class FakeEventSource {
    constructor() {
      source = this;
    }
    addEventListener() {}
    close() {}
    emit(payload) {
      this.onmessage({ data: JSON.stringify(payload) });
    }
  }
  const h = mount(t, {
    EventSource: FakeEventSource,
    document,
    setTimeout: () => ({ active: false }),
    clearTimeout() {},
  });
  for (const callback of h.mounted) callback();
  h.requests[0].resolve({ entries: [] });
  await flushMicrotasks();
  h.app.live.value = true;
  h.app.stream();
  document.setHidden(true);
  for (let i = 1; i <= 2005; i++)
    source.emit({ id: 'row-' + i, time: '2026-01-01T00:00:00Z', message: 'row ' + i });
  document.setHidden(false);
  const ids = h.app.data.value.entries.map((entry) => entry.id);
  assert.equal(ids.length, 2000);
  assert.equal(ids[0], 'row-2005');
  assert.equal(ids.at(-1), 'row-6');
});
