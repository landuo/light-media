import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { parse, compileScript } from '@vue/compiler-sfc';
import ts from 'typescript';
import * as vue from 'vue';
import * as exploreFeed from '../src/features/explore-feed.ts';
import * as exploreMedia from '../src/features/explore-media.ts';

const { descriptor } = parse(
  readFileSync(new URL('../src/components/MediaCards.vue', import.meta.url), 'utf8'),
);
const compiled = ts.transpileModule(
  compileScript(descriptor, { id: 'media-cards-containment', inlineTemplate: true }).content,
  { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 } },
).outputText;

function render(items) {
  const module = { exports: {} };
  const components = new Proxy({}, { get: (_, name) => ({ name: String(name) }) });
  new Function('require', 'exports', compiled)((name) => {
    if (name === 'vue') return { ...vue };
    if (name.startsWith('vuetify/')) return components;
    if (name === '../api')
      return {
        go() {},
        image: (path) => (path ? 'image:' + path : ''),
        label: (value) => value,
      };
    if (name === '../features/search-session') return { startSearch() {} };
    if (name === '../features/explore-feed') return exploreFeed;
    if (name === '../features/explore-media') return exploreMedia;
    if (name === '../assets/tmdb.png') return { __esModule: true, default: 'tmdb.png' };
    if (name === '../assets/douban.png') return { __esModule: true, default: 'douban.png' };
    if (name === '../assets/bangumi.png') return { __esModule: true, default: 'bangumi.png' };
    if (name.endsWith('.vue')) return { __esModule: true, default: { name: String(name) } };
    throw new Error('unexpected dependency ' + name);
  }, module.exports);
  const state = vue.reactive({ items, quickActions: false, originalActions: false });
  const setup = module.exports.default.setup(state, { expose() {}, emit() {} });
  return { state, render: () => setup({ $emit() {} }, []) };
}

function nodes(root) {
  const out = [];
  const visit = (node) => {
    if (node == null || typeof node !== 'object') return;
    if (Array.isArray(node)) return node.forEach(visit);
    out.push(node);
    // MediaPoster exposes a scoped slot; the stub has no rendered slot props.
    if (String(node.type?.name || '').includes('MediaPoster')) return;
    if (Array.isArray(node.children)) node.children.forEach(visit);
    else if (node.children && typeof node.children === 'object') {
      for (const [key, slot] of Object.entries(node.children))
        if (!key.startsWith('_') && typeof slot === 'function') visit(slot());
    } else if (node.children) visit(node.children);
  };
  visit(root);
  return out;
}

const media = (index) => ({
  id: index + 1,
  source: 'themoviedb',
  media_type: 'movie',
  title: 'Movie ' + index,
  poster_path: '/poster' + index + '.jpg',
  year: 2026,
});

test('only large poster grids enable containment and every card stays in order', () => {
  const small = render(Array.from({ length: 39 }, (_, index) => media(index)));
  const smallRoot = nodes(small.render()).find((node) =>
    String(node.props?.class || '')
      .split(' ')
      .includes('media-grid'),
  );
  assert.equal(String(smallRoot.props.class).includes('is-contained'), false);
  assert.equal(nodes(small.render()).filter((node) => node.type === 'article').length, 39);

  const large = render(Array.from({ length: 40 }, (_, index) => media(index)));
  const largeRoot = nodes(large.render()).find((node) =>
    String(node.props?.class || '')
      .split(' ')
      .includes('media-grid'),
  );
  assert.match(String(largeRoot.props.class), /\bis-contained\b/);
  const articles = nodes(large.render()).filter((node) => node.type === 'article');
  assert.equal(articles.length, 40, 'every poster card remains rendered');
  assert.deepEqual(
    articles.map((node) => node.key ?? node.props.key).slice(0, 2),
    ['themoviedb/movie/1/', 'themoviedb/movie/2/'],
    'cards keep their stable keys and order',
  );
});

test('poster card containment uses the fixed aspect-ratio height estimate and stays scoped to the grid', () => {
  const source = readFileSync(new URL('../src/components/MediaCards.vue', import.meta.url), 'utf8');
  assert.match(
    source,
    /\.media-grid\.is-contained > \.media-card \{\s*content-visibility: auto;\s*contain-intrinsic-size: auto 240px;/,
  );
  assert.match(source, /aspect-ratio: 2\/3;/);
});
