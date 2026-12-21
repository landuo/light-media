import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { parse, compileScript } from '@vue/compiler-sfc';
import ts from 'typescript';
import * as vue from 'vue';
import * as realApi from '../src/api.ts';
import * as resources from '../src/features/resources.ts';
import * as searchProgress from '../src/features/search-progress.ts';

const { descriptor } = parse(
  readFileSync(new URL('../src/components/Resources.vue', import.meta.url), 'utf8'),
);
const compiled = ts.transpileModule(compileScript(descriptor, { id: 'resources-guard' }).content, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
}).outputText;

function mount(t, sites, route = 'resources/movie/42') {
  const searches = [];
  const ui = vue.reactive({ settings: { sites } });
  const module = { exports: {} };
  const storage = new Map();
  new Function('require', 'exports', 'localStorage', compiled)(
    (name) => {
      if (name === 'vue')
        return {
          ...vue,
          onMounted() {},
          onActivated() {},
          onUnmounted() {},
        };
      if (name === 'vuetify' || name.startsWith('vuetify/'))
        return new Proxy({}, { get: (_, key) => ({ name: String(key) }) });
      if (name === '../api')
        return {
          ...realApi,
          ui,
          searchStream: async (body) => {
            searches.push(body);
          },
        };
      if (name === '../features/resources') return resources;
      if (name === '../features/search-progress') return searchProgress;
      if (name === '../features/search-session')
        return { useExplicitSearch() {}, startSearch() {} };
      if (name.endsWith('.vue')) return { __esModule: true, default: { name: String(name) } };
      throw new Error('unexpected dependency ' + name);
    },
    module.exports,
    {
      getItem: (key) => storage.get(key) ?? null,
      setItem: (key, value) => storage.set(key, String(value)),
    },
  );
  const scope = vue.effectScope();
  const app = scope.run(() => module.exports.default.setup({ route }, { expose() {}, emit() {} }));
  t.after(() => scope.stop());
  return { app, searches };
}

test('searching without selected resource sites reports why and leaves existing state alone', async (t) => {
  const h = mount(t, [
    { id: 'one', name: 'One', enabled: true },
    { id: 'off', name: 'Off', enabled: false },
  ]);
  h.app.selectedSites.value = [];
  h.app.output.value = { candidates: [{ resource: { id: 'kept' } }] };
  await h.app.search();
  assert.deepEqual(
    h.searches,
    [],
    'the backend never receives an empty selection that falls back to all sites',
  );
  assert.equal(h.app.error.value, '请至少选择一个资源站点');
  assert.equal(
    h.app.output.value.candidates[0].resource.id,
    'kept',
    'the previous results stay visible',
  );
});

test('searching with no enabled sites points to site management', async (t) => {
  const h = mount(t, [{ id: 'off', name: 'Off', enabled: false }]);
  await h.app.search();
  assert.deepEqual(h.searches, []);
  assert.equal(h.app.error.value, '请先在站点管理中添加并启用资源站点');
});

test('a non-empty selection still starts the search with those site ids', async (t) => {
  const h = mount(t, [{ id: 'one', name: 'One', enabled: true }]);
  h.app.selectedSites.value = ['one'];
  await h.app.search();
  assert.equal(h.searches.length, 1);
  assert.deepEqual(h.searches[0].site_ids, ['one']);
  assert.equal(
    h.searches[0].mappings.length,
    0,
    'mappings remain the confirmed rules loaded for this media',
  );
});

test('the top refresh cannot start a TV search before existing mappings finish loading', async (t) => {
  const h = mount(t, [{ id: 'one', name: 'One', enabled: true }], 'resources/tv/42');
  assert.equal(h.app.mappingsLoading.value, true);
  h.app.selectedSites.value = ['one'];
  await h.app.search();
  assert.equal(h.searches.length, 0);
  assert.equal(h.app.error.value, '正在加载已有季集映射，请稍候');
  h.app.mappingsLoading.value = false;
  await h.app.search();
  assert.equal(h.searches.length, 1);
  assert.equal(h.searches[0].media_type, 'tv');
  assert.equal(h.searches[0].season, 1);
  assert.deepEqual(h.searches[0].site_ids, ['one']);
});
