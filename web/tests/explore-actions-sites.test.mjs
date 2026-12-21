import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { parse, compileScript } from '@vue/compiler-sfc';
import ts from 'typescript';
import * as vue from 'vue';
import * as exploreActions from '../src/features/explore-actions.ts';

const { descriptor } = parse(
  readFileSync(new URL('../src/components/ExploreActions.vue', import.meta.url), 'utf8'),
);
const compiled = ts.transpileModule(compileScript(descriptor, { id: 'explore-actions' }).content, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
}).outputText;

async function mount(t, settings, manageResponse) {
  const requests = [];
  const ui = vue.reactive({ settings });
  const module = { exports: {} };
  new Function('require', 'exports', compiled)((name) => {
    if (name === 'vue')
      return {
        ...vue,
        onDeactivated() {},
        onUnmounted() {},
      };
    if (name === 'vuetify')
      return {
        useDisplay: () => ({
          smAndUp: vue.ref(true),
          mdAndUp: vue.ref(true),
          mdAndDown: vue.ref(false),
        }),
      };
    if (name.startsWith('vuetify/components/'))
      return new Proxy({}, { get: (_, key) => ({ name: String(key) }) });
    if (name === '../api')
      return {
        api: async (path) => {
          requests.push(path);
          if (path === '/settings') return settings;
          if (path === '/sites/manage') return manageResponse;
          throw new Error('unexpected request ' + path);
        },
        errorText: (error) => error.message,
        image: (path) => path,
        label: (value) => value,
        toast() {},
        ui,
      };
    if (name === '../features/bounded-read') return { boundedRead: (fn, signal) => fn(signal) };
    if (name === '../features/search-session') return { startSearch() {} };
    if (name === '../features/explore-actions') return exploreActions;
    throw new Error('unexpected dependency ' + name);
  }, module.exports);
  const scope = vue.effectScope();
  const app = scope.run(() => module.exports.default.setup({}, { expose() {}, emit() {} }));
  t.after(() => scope.stop());
  return { app, requests, ui };
}

const movie = { id: 42, media_type: 'movie', source: 'themoviedb', title: 'Synthetic Movie' };
const manage = {
  sites: [
    { config: { id: 'managed', name: 'Managed', enabled: true } },
    { config: { id: 'off', name: 'Off', enabled: false } },
  ],
};

test('search action reads enabled sites from loaded settings without a sites/manage request', async (t) => {
  const h = await mount(t, {
    sites: [
      { id: 'one', name: 'One', enabled: true },
      { id: 'off', name: 'Off', enabled: false },
    ],
    indexer_sites: ['one', 'off'],
  });
  await h.app.open(movie, 'search');
  assert.equal(h.app.phase.value, 'sites');
  assert.deepEqual(h.app.sites.value, [{ id: 'one', name: 'One' }]);
  assert.deepEqual(h.app.selectedSites.value, ['one']);
  assert.deepEqual(h.requests, [], 'the full sites/manage payload is not re-read for search');
});

test('search action falls back to sites/manage only when settings has no site list', async (t) => {
  const h = await mount(t, { indexer_sites: ['managed'] }, manage);
  await h.app.open(movie, 'search');
  assert.deepEqual(h.requests, ['/sites/manage']);
  assert.equal(h.app.phase.value, 'sites');
  assert.deepEqual(h.app.sites.value, [{ id: 'managed', name: 'Managed' }]);
  assert.deepEqual(h.app.selectedSites.value, ['managed']);
});
