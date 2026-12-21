import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { parse, compileScript } from '@vue/compiler-sfc';
import ts from 'typescript';
import * as vue from 'vue';
import * as realApi from '../src/api.ts';
import * as subscriptions from '../src/features/subscriptions.ts';

const source = readFileSync(new URL('../src/components/Catalog.vue', import.meta.url), 'utf8');
const descriptor = parse(source).descriptor;
const compiledScript = ts.transpileModule(
  compileScript(descriptor, { id: 'catalog-audit' }).content,
  {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  },
).outputText;
const compiledInline = ts.transpileModule(
  compileScript(descriptor, { id: 'catalog-inline', inlineTemplate: true }).content,
  { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 } },
).outputText;

function deps(api, hooks = {}) {
  const components = new Proxy({}, { get: (_, key) => ({ name: String(key) }) });
  return (name) => {
    if (name === 'vue')
      return {
        ...vue,
        onMounted: (fn) => (hooks.onMounted || (() => {}))(fn),
        onDeactivated: (fn) => hooks.onDeactivated?.(fn),
        onUnmounted: (fn) => hooks.onUnmounted?.(fn),
      };
    if (name.startsWith('vuetify/')) return components;
    if (name === '../api')
      return {
        ...realApi,
        api,
        action: async (fn) => fn().catch(() => undefined),
        image: () => '',
        go: () => {},
        ui: vue.reactive({ settings: { secret_state: { tmdb: true } } }),
      };
    if (name === '../features/subscriptions') return subscriptions;
    if (name === '../features/search-session') return { startSearch() {}, useExplicitSearch() {} };
    if (name.endsWith('.vue'))
      return { __esModule: true, default: { name: name.split('/').at(-1) } };
    throw new Error('unexpected dependency ' + name);
  };
}

test('next/previous page handlers ignore repeated clicks while a page request is in flight', async (t) => {
  let resolvePage;
  const requests = [];
  const module = { exports: {} };
  new Function('require', 'exports', compiledScript)(
    deps((path) => {
      requests.push(path);
      return new Promise((resolve) => {
        resolvePage = resolve;
      });
    }),
    module.exports,
  );
  const scope = vue.effectScope();
  const app = scope.run(() =>
    module.exports.default.setup({ route: 'search?query=test' }, { expose() {}, emit() {} }),
  );
  t.after(() => scope.stop());
  app.page.value = 1;
  app.total.value = 3;
  app.hasMore.value = true;
  const first = app.nextPage();
  assert.equal(app.page.value, 2);
  assert.equal(requests.length, 1);
  const second = app.nextPage();
  assert.equal(second, undefined, 'a rapid second click is ignored while loading');
  assert.equal(app.page.value, 2);
  assert.equal(requests.length, 1);
  resolvePage({ results: [], total_pages: 3, has_more: true });
  await first;
  assert.equal(app.loading.value, false);
  const third = app.nextPage();
  assert.equal(app.page.value, 3);
  assert.equal(requests.length, 2);
  resolvePage({ results: [], total_pages: 3, has_more: false });
  await third;
  assert.equal(app.nextPage(), undefined, 'cannot page past the last page');
  assert.equal(app.page.value, 3);
  assert.equal(requests.length, 2);
});

test('an actor without credits gets an explicit empty state instead of a blank grid', async (t) => {
  const mounted = [];
  const module = { exports: {} };
  const api = async (path) => {
    if (path.startsWith('/catalog/person/credits')) return { results: [] };
    if (path.startsWith('/catalog/person')) return { id: 123, name: 'Synthetic Actor' };
    throw new Error('unexpected request ' + path);
  };
  new Function('require', 'exports', compiledInline)(
    deps(api, { onMounted: (fn) => mounted.push(fn) }),
    module.exports,
  );
  const scope = vue.effectScope();
  const render = scope.run(() =>
    module.exports.default.setup({ route: 'person/123' }, { expose() {}, emit() {} }),
  );
  t.after(() => scope.stop());
  for (const fn of mounted) await fn();
  for (let i = 0; i < 8; i++) await Promise.resolve();
  await vue.nextTick();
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
  visit(render({}, []));
  const text = (node) => {
    if (node == null) return '';
    if (typeof node === 'string') return node;
    if (Array.isArray(node)) return node.map(text).join(' ');
    if (typeof node !== 'object') return '';
    if (typeof node.children?.default === 'function') return text(node.children.default());
    return text(node.children);
  };
  const empty = nodes.find((node) => node.props?.class === 'empty-state');
  assert.ok(empty, 'the person page renders an empty state');
  assert.match(text(empty), /暂无出演作品/);
  assert.equal(
    nodes.some((node) => node.type?.name === 'MediaCards'),
    false,
  );
});
