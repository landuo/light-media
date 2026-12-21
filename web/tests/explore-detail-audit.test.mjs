import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { parse, compileScript } from '@vue/compiler-sfc';
import ts from 'typescript';
import * as vue from 'vue';
import * as exploreMedia from '../src/features/explore-media.ts';

const { descriptor } = parse(
  readFileSync(new URL('../src/components/ExploreDetail.vue', import.meta.url), 'utf8'),
);
const compiled = ts.transpileModule(
  compileScript(descriptor, { id: 'explore-detail-audit', inlineTemplate: true }).content,
  { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 } },
).outputText;

function text(node) {
  if (node == null) return '';
  if (typeof node === 'string') return node;
  if (Array.isArray(node)) return node.map(text).join(' ');
  if (typeof node !== 'object') return '';
  if (typeof node.children?.default === 'function') return text(node.children.default());
  return text(node.children);
}
function collect(root) {
  const out = [];
  const visit = (node) => {
    if (node == null || typeof node !== 'object') return;
    if (Array.isArray(node)) return node.forEach(visit);
    out.push(node);
    if (Array.isArray(node.children)) node.children.forEach(visit);
    else if (node.children && typeof node.children === 'object') {
      for (const [key, slot] of Object.entries(node.children))
        if (!key.startsWith('_') && typeof slot === 'function') visit(slot());
    }
  };
  visit(root);
  return out;
}

async function mount(t, route, apiResult) {
  const mounted = [];
  const requests = [];
  const module = { exports: {} };
  const components = new Proxy({}, { get: (_, key) => ({ name: String(key) }) });
  new Function('require', 'exports', compiled)((name) => {
    if (name === 'vue') return { ...vue, onMounted: (fn) => mounted.push(fn) };
    if (name.startsWith('vuetify/')) return components;
    if (name === '../api')
      return {
        api: async (path) => {
          requests.push(path);
          return apiResult();
        },
        errorText: (error) => error.message,
      };
    if (name === '../features/explore-media')
      return {
        ...exploreMedia,
        exploreImage: (media, path) => path || (media.source || '') + ':poster',
      };
    if (name.endsWith('.vue'))
      return { __esModule: true, default: { name: name.split('/').at(-1).replace('.vue', '') } };
    throw new Error('unexpected dependency ' + name);
  }, module.exports);
  const scope = vue.effectScope();
  const state = vue.reactive({ route });
  const render = scope.run(() => module.exports.default.setup(state, { expose() {}, emit() {} }));
  const flush = async () => {
    for (let i = 0; i < 8; i++) await Promise.resolve();
    await vue.nextTick();
  };
  t.after(() => scope.stop());
  for (const fn of mounted) await fn();
  await flush();
  const nodes = () => collect(render({}, []));
  return { nodes, flush, requests };
}

test('a successful non-object detail response becomes a retryable error instead of a blank page', async (t) => {
  let result = [];
  const h = await mount(t, 'explore-detail/themoviedb/movie/42?title=Test', () => result);
  const alerts = () => h.nodes().filter((node) => node.props?.role === 'alert');
  assert.equal(alerts().length, 1);
  assert.match(text(alerts()[0]), /影视详情返回格式无效/);
  assert.equal(
    h.nodes().some((node) => node.type?.name === 'MediaDetailLayout'),
    false,
    'no detail shell is rendered from an invalid payload',
  );
  result = { id: 42, media_type: 'movie', title: 'Test' };
  const retry = h.nodes().find((node) => node.type?.name === 'VBtn' && text(node).includes('重试'));
  assert.ok(retry);
  await retry.props.onClick();
  await h.flush();
  assert.equal(alerts().length, 0);
  const detail = h.nodes().find((node) => node.type?.name === 'MediaDetailLayout');
  assert.ok(detail);
  assert.equal(detail.props.media.title, 'Test');
  assert.equal(detail.props.media.source, 'themoviedb');
  assert.equal(detail.props.media.source_id, '42');
  assert.equal(h.requests.length, 2);
});
