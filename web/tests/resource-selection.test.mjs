import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { parse, compileScript } from '@vue/compiler-sfc';
import ts from 'typescript';
import * as vue from 'vue';
import * as resources from '../src/features/resources.ts';

const { descriptor } = parse(
  readFileSync(new URL('../src/components/ResourceSearchResults.vue', import.meta.url), 'utf8'),
);
const compiled = ts.transpileModule(
  compileScript(descriptor, { id: 'resource-selection', inlineTemplate: true }).content,
  { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 } },
).outputText;

function render(props) {
  const module = { exports: {} };
  const components = new Proxy({}, { get: (_, name) => ({ name }) });
  new Function('require', 'exports', compiled)((name) => {
    if (name === 'vue')
      return {
        ...vue,
        useModel: (raw, key) => ({
          get value() {
            return raw[key];
          },
          set value(_value) {},
        }),
      };
    if (name.startsWith('vuetify/')) return components;
    if (name === '../features/resources') return resources;
    if (name === './ResourceCard.vue')
      return { __esModule: true, default: { name: 'ResourceCard' } };
    throw new Error('unexpected dependency ' + name);
  }, module.exports);
  const state = vue.reactive(props);
  const setup = module.exports.default.setup(state, { expose() {}, emit() {} });
  return { state, render: () => setup({ $emit() {} }, []) };
}

function cards(root) {
  const out = [];
  const visit = (node) => {
    if (node == null || typeof node !== 'object') return;
    if (Array.isArray(node)) return node.forEach(visit);
    if (node.type?.name === 'ResourceCard') out.push(node);
    if (Array.isArray(node.children)) node.children.forEach(visit);
    else if (node.children && typeof node.children === 'object') {
      for (const [key, slot] of Object.entries(node.children))
        if (!key.startsWith('_') && typeof slot === 'function') visit(slot());
    } else if (node.children) visit(node.children);
  };
  visit(root);
  return out;
}

const candidate = (id) => ({
  resource: { id, site_id: 'one', title: id, size: 100 },
  accepted: true,
});

test('grouped resource cards get per-card selection when the selected key changes', () => {
  const first = [candidate('a')];
  const second = [candidate('b'), candidate('a')];
  const { state, render: view } = render({
    groups: [first, second],
    results: [...first, ...second],
    names: {},
    downloads: {},
    selected: [resources.candidateKey(first[0])],
    view: 'card',
    hasCandidates: true,
    loading: false,
  });
  assert.deepEqual(
    cards(view()).map((node) => node.props.selected),
    [true, false],
  );
  assert.ok(cards(view()).every((node) => typeof node.props.selected === 'boolean'));

  state.selected = [resources.candidateKey(first[0]), resources.candidateKey(second[0])];
  assert.deepEqual(
    cards(view()).map((node) => node.props.selected),
    [true, true],
    'adding a second selection leaves the first card on the same boolean prop',
  );
});

test('list-view resource cards also receive boolean membership', () => {
  const rows = [candidate('a'), candidate('b'), candidate('c')];
  const { render: view } = render({
    groups: rows.map((row) => [row]),
    results: rows,
    names: {},
    downloads: {},
    selected: [resources.candidateKey(rows[1])],
    view: 'list',
    hasCandidates: true,
    loading: false,
  });
  assert.deepEqual(
    cards(view()).map((node) => node.props.selected),
    [false, true, false],
  );
  assert.ok(cards(view()).every((node) => typeof node.props.selected === 'boolean'));
});

function allNodes(root) {
  const out = [];
  const visit = (node) => {
    if (node == null || typeof node !== 'object') return;
    if (Array.isArray(node)) return node.forEach(visit);
    out.push(node);
    if (Array.isArray(node.children)) node.children.forEach(visit);
    else if (node.children && typeof node.children === 'object') {
      for (const [key, slot] of Object.entries(node.children))
        if (!key.startsWith('_') && typeof slot === 'function') visit(slot());
    } else if (node.children) visit(node.children);
  };
  visit(root);
  return out;
}

test('large result sets opt into containment without dropping or changing cards', () => {
  const make = (count) => Array.from({ length: count }, (_, index) => [candidate('c' + index)]);
  const props = (count, view) => {
    const groups = make(count);
    return {
      groups,
      results: groups.flat(),
      names: {},
      downloads: {},
      selected: [],
      view,
      hasCandidates: true,
      loading: false,
    };
  };
  const rootOf = (root, base) =>
    allNodes(root).find((node) =>
      String(node.props?.class || '')
        .split(' ')
        .includes(base),
    );

  const small = render(props(39, 'card'));
  assert.equal(
    String(rootOf(small.render(), 'release-grid').props.class).includes('is-contained'),
    false,
  );
  assert.equal(cards(small.render()).length, 39);

  const large = render(props(40, 'card'));
  assert.match(String(rootOf(large.render(), 'release-grid').props.class), /\bis-contained\b/);
  assert.equal(cards(large.render()).length, 40, 'every result card stays in the DOM');

  const list = render(props(40, 'list'));
  assert.match(String(rootOf(list.render(), 'resource-list').props.class), /\bis-contained\b/);
  assert.equal(cards(list.render()).length, 40);

  const source = readFileSync(
    new URL('../src/components/ResourceSearchResults.vue', import.meta.url),
    'utf8',
  );
  assert.match(
    source,
    /\.release-grid\.is-contained :deep\(\.release-card\) \{[^}]*content-visibility: auto;/,
  );
  assert.match(source, /contain-intrinsic-size: auto 280px;/);
  assert.match(
    source,
    /\.resource-list\.is-contained :deep\(\.release-card\) \{[^}]*content-visibility: auto;/,
  );
  assert.match(source, /contain-intrinsic-size: auto 120px;/);
});
