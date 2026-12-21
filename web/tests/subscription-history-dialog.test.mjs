import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { parse, compileScript } from '@vue/compiler-sfc';
import ts from 'typescript';
import * as vue from 'vue';

const { descriptor } = parse(
  readFileSync(new URL('../src/components/SubscriptionHistoryDialog.vue', import.meta.url), 'utf8'),
);
const compiled = ts.transpileModule(
  compileScript(descriptor, { id: 'subscription-history', inlineTemplate: true }).content,
  { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 } },
).outputText;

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

async function mount(t, initial = [], failures = 0) {
  const items = initial.slice();
  const requests = [];
  const mounted = [];
  const module = { exports: {} };
  let remainingFailures = failures;
  new Function('require', 'exports', compiled)((name) => {
    if (name === 'vue')
      return {
        ...vue,
        onMounted: (fn) => mounted.push(fn),
      };
    if (name.startsWith('vuetify/'))
      return new Proxy({}, { get: (_, key) => ({ name: String(key) }) });
    if (name === '../api')
      return {
        api: async (path, body, method) => {
          requests.push({ path, method });
          if (method !== 'DELETE' && remainingFailures > 0) {
            remainingFailures--;
            throw new Error('订阅历史读取失败');
          }
          if (method === 'DELETE') {
            const id = decodeURIComponent(path.split('/').at(-1));
            const index = items.findIndex((item) => item.id === id);
            if (index >= 0) items.splice(index, 1);
            return { deleted: true };
          }
          return items.map((item) => ({ ...item }));
        },
        action: async (fn) => fn(),
        errorText: (error) => error.message,
        image: (path) => (path ? 'tmdb:' + path : ''),
      };
    if (name === '../features/explore-media')
      return {
        exploreImage: (media, path) => (path ? 'explore:' + media.source + ':' + path : ''),
      };
    throw new Error('unexpected dependency ' + name);
  }, module.exports);
  const scope = vue.effectScope();
  const state = vue.reactive({});
  const render = scope.run(() => module.exports.default.setup(state, { expose() {}, emit() {} }));
  const flush = async () => {
    for (let i = 0; i < 8; i++) await Promise.resolve();
    await vue.nextTick();
  };
  t.after(() => scope.stop());
  for (const callback of mounted) callback();
  await flush();
  const nodes = () => collect(render({ $emit() {}, emit() {} }, []));
  return { requests, nodes, flush };
}

const history = [
  {
    id: 'movie-one',
    name: 'Movie One',
    year: 2024,
    type: '电影',
    poster: '/movie.jpg',
    date: '2026-12-20',
    description: '第一次订阅',
  },
  {
    id: 'tv-two',
    name: 'Series Two',
    year: 2025,
    type: '电视剧',
    season: 2,
    poster: '/series.jpg',
    date: '2026-12-19',
    source: 'douban',
    media_source: 'douban',
  },
  { id: 'no-poster', name: 'No Poster', type: '电影' },
];

test('history posters load lazily and labels are built from the loaded rows', async (t) => {
  const h = await mount(t, history);
  const images = h.nodes().filter((node) => node.type === 'img');
  assert.equal(images.length, 2, 'rows without a poster render no image');
  assert.deepEqual(
    images.map((node) => ({
      src: node.props.src,
      loading: node.props.loading,
      decoding: node.props.decoding,
    })),
    [
      { src: 'tmdb:/movie.jpg', loading: 'lazy', decoding: 'async' },
      { src: 'explore:douban:/series.jpg', loading: 'lazy', decoding: 'async' },
    ],
  );
  const strong = h.nodes().filter((node) => node.type === 'strong');
  assert.deepEqual(
    strong.map((node) => text(node)),
    ['Movie One (2024)', 'Series Two (2025) 第 2 季', 'No Poster'],
  );
  assert.deepEqual(
    h.requests.map((request) => request.path),
    ['/subscriptions/history?count=100'],
  );
});

test('deleting a history row still targets the row id and rerenders remaining labels', async (t) => {
  const h = await mount(t, history);
  let deletes = h
    .nodes()
    .filter((node) => node.type === 'button' && node.props.class === 'history-delete');
  assert.equal(deletes.length, 3);
  await deletes[0].props.onClick();
  await h.flush();
  assert.deepEqual(
    h.requests.map((request) => request.path),
    ['/subscriptions/history?count=100', '/subscriptions/history/movie-one'],
  );
  deletes = h
    .nodes()
    .filter((node) => node.type === 'button' && node.props.class === 'history-delete');
  assert.equal(deletes.length, 2);
  assert.deepEqual(
    h
      .nodes()
      .filter((node) => node.type === 'strong')
      .map((node) => text(node)),
    ['Series Two (2025) 第 2 季', 'No Poster'],
  );
});

test('a failed history read shows an error with retry instead of the empty state', async (t) => {
  const h = await mount(t, [], 1);
  let alerts = h.nodes().filter((node) => node.props?.role === 'alert');
  assert.equal(alerts.length, 1);
  assert.match(text(alerts[0]), /订阅历史读取失败/);
  assert.equal(
    h.nodes().some((node) => node.props?.class === 'history-empty'),
    false,
    'a failed read must not claim there is no history',
  );
  const retry = h.nodes().find((node) => node.type === 'button' && text(node).trim() === '重试');
  assert.ok(retry, 'the error offers a retry control');
  await retry.props.onClick();
  await h.flush();
  alerts = h.nodes().filter((node) => node.props?.role === 'alert');
  assert.equal(alerts.length, 0);
  assert.ok(h.nodes().some((node) => node.props?.class === 'history-empty'));
});
