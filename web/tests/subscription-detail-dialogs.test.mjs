import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { parse, compileScript } from '@vue/compiler-sfc';
import ts from 'typescript';
import * as vue from 'vue';

function compile(name) {
  const { descriptor } = parse(
    readFileSync(new URL('../src/components/' + name + '.vue', import.meta.url), 'utf8'),
  );
  return ts.transpileModule(compileScript(descriptor, { id: name, inlineTemplate: true }).content, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  }).outputText;
}
const sources = {
  files: compile('SubscriptionFilesDialog'),
  season: compile('SubscriptionSeasonDialog'),
};

function text(node) {
  if (node == null) return '';
  if (typeof node === 'string') return node;
  if (Array.isArray(node)) return node.map(text).join('');
  if (typeof node !== 'object') return '';
  if (typeof node.children === 'function') return text(node.children());
  if (node.children && typeof node.children === 'object') {
    const slot = node.children.default;
    return typeof slot === 'function' ? text(slot()) : text(node.children);
  }
  return text(node.children);
}
function collect(root) {
  const nodes = [];
  const visit = (node) => {
    if (node == null || typeof node !== 'object') return;
    if (Array.isArray(node)) return node.forEach(visit);
    nodes.push(node);
    if (Array.isArray(node.children)) node.children.forEach(visit);
    else if (node.children && typeof node.children === 'object') {
      for (const [key, slot] of Object.entries(node.children))
        if (!key.startsWith('_') && typeof slot === 'function') visit(slot());
    }
  };
  visit(root);
  return nodes;
}

async function mount(t, kind, props, success) {
  const apiCalls = [];
  const mounted = [];
  let failNext = true;
  const module = { exports: {} };
  new Function('require', 'exports', sources[kind])((name) => {
    if (name === 'vue') return { ...vue, onMounted: (fn) => mounted.push(fn) };
    if (name.startsWith('vuetify/'))
      return new Proxy({}, { get: (_, key) => ({ name: String(key) }) });
    if (name === '../api')
      return {
        api: async (path) => {
          apiCalls.push(path);
          if (failNext) {
            failNext = false;
            throw new Error('读取失败，请重试');
          }
          return success;
        },
        errorText: (error) => error.message,
      };
    throw new Error('unexpected dependency ' + name);
  }, module.exports);
  const scope = vue.effectScope();
  const state = vue.reactive(props);
  const render = scope.run(() => module.exports.default.setup(state, { expose() {}, emit() {} }));
  const flush = async () => {
    for (let i = 0; i < 8; i++) await Promise.resolve();
    await vue.nextTick();
  };
  t.after(() => scope.stop());
  for (const callback of mounted) await callback();
  await flush();
  const nodes = () => collect(render({ $emit() {}, emit() {} }, []));
  return { nodes, flush, apiCalls };
}

const filesData = {
  media: { title: 'Synthetic Series' },
  summary: { total: 2, library: 1, downloading: 0, missing: 1, unaired: 0, excluded: 0 },
  episodes: [
    {
      episode: 1,
      title: 'Episode One',
      status: 'library',
      files: [{ path: '/media/e1.mkv', size: 10 }],
      downloads: [],
    },
    { episode: 2, title: 'Episode Two', status: 'missing', files: [], downloads: [] },
  ],
};
const seasonsData = {
  media: { title: 'Synthetic Series' },
  seasons: [
    {
      season: 1,
      name: '第 1 季',
      subscribed: true,
      episodes: 10,
      library: 5,
      downloading: 1,
      missing: 4,
    },
  ],
};

test('file details show a failed read with retry instead of a blank body', async (t) => {
  const h = await mount(
    t,
    'files',
    { subid: 'sub-1', season: 2, title: 'Synthetic Series' },
    filesData,
  );
  assert.deepEqual(h.apiCalls, ['/subscriptions/sub-1/files?season=2']);
  let alerts = h.nodes().filter((node) => node.props?.role === 'alert');
  assert.equal(alerts.length, 1);
  assert.match(text(alerts[0]), /读取失败，请重试/);
  assert.equal(
    h.nodes().some((node) => node.type === 'table'),
    false,
  );
  const retry = h.nodes().find((node) => node.type === 'button' && text(node).trim() === '重试');
  assert.ok(retry);
  await retry.props.onClick();
  await h.flush();
  alerts = h.nodes().filter((node) => node.props?.role === 'alert');
  assert.equal(alerts.length, 0);
  assert.equal(h.nodes().filter((node) => node.type === 'table').length, 1);
  assert.match(h.nodes().map(text).join(' '), /共 2 集.*已入库 1.*缺集 1/);
  assert.equal(h.nodes().filter((node) => node.type === 'tr').length, 3, 'header + two episodes');
});

test('season details show a failed read with retry instead of a blank table', async (t) => {
  const h = await mount(t, 'season', { subid: 'sub-1', title: 'Synthetic Series' }, seasonsData);
  assert.deepEqual(h.apiCalls, ['/subscriptions/sub-1/seasons']);
  let alerts = h.nodes().filter((node) => node.props?.role === 'alert');
  assert.equal(alerts.length, 1);
  assert.match(text(alerts[0]), /读取失败，请重试/);
  assert.equal(
    h.nodes().some((node) => node.type === 'table'),
    false,
  );
  const retry = h.nodes().find((node) => node.type === 'button' && text(node).trim() === '重试');
  assert.ok(retry);
  await retry.props.onClick();
  await h.flush();
  alerts = h.nodes().filter((node) => node.props?.role === 'alert');
  assert.equal(alerts.length, 0);
  const rows = h.nodes().filter((node) => node.type === 'tr');
  assert.equal(rows.length, 2, 'header + one season');
  assert.match(text(rows[1]), /第 1 季.*已订阅.*10.*5.*1.*4/);
});
