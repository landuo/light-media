import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { parse, compileScript } from '@vue/compiler-sfc';
import ts from 'typescript';
import * as vue from 'vue';
import { loadDirectoryTransferTypes } from '../src/features/directory-transfer-types.ts';

const { descriptor } = parse(
  readFileSync(new URL('../src/components/DirectoryManager.vue', import.meta.url), 'utf8'),
);
const compiled = ts.transpileModule(
  compileScript(descriptor, { id: 'directory-load', inlineTemplate: true }).content,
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

async function mount(t, options = {}) {
  let fail = options.fail ?? true;
  const mounted = [];
  const requests = [];
  const module = { exports: {} };
  const components = new Proxy({}, { get: (_, key) => ({ name: String(key) }) });
  new Function('require', 'exports', compiled)((name) => {
    if (name === 'vue') return { ...vue, onMounted: (fn) => mounted.push(fn) };
    if (name.startsWith('vuetify/')) return components;
    if (name === '../features/directory-transfer-types')
      return {
        loadDirectoryTransferTypes: options.realTransferTypes
          ? loadDirectoryTransferTypes
          : async () => {},
      };
    if (name === '../api')
      return {
        api: async (path) => {
          requests.push(path);
          if (path === '/directories/manage') {
            if (fail) throw new Error('读取目录失败');
            return {
              directories: [
                {
                  config: {
                    id: 'existing',
                    name: 'Existing',
                    source_path: '/src',
                    library_path: '/library',
                    mode: 'hardlink',
                    monitor_type: 'monitor',
                    enabled: true,
                  },
                },
              ],
            };
          }
          if (path === '/directories/transfer-types')
            return { transtype: { link: '硬链', copy: '复制' } };
          return {};
        },
        action: async (fn) => fn(),
        clone: (value) => structuredClone(value),
        errorText: (error) => error.message,
        refreshSettings: async () => ({}),
        toast: () => {},
      };
    if (name.endsWith('.vue')) return { __esModule: true, default: { name: String(name) } };
    throw new Error('unexpected dependency ' + name);
  }, module.exports);
  const scope = vue.effectScope();
  const render = scope.run(() => module.exports.default.setup({}, { expose() {}, emit() {} }));
  const flush = async () => {
    for (let i = 0; i < 8; i++) await Promise.resolve();
    await vue.nextTick();
  };
  t.after(() => scope.stop());
  for (const fn of mounted) await fn();
  await flush();
  const nodes = () => collect(render({}, []));
  return {
    nodes,
    flush,
    requests,
    succeed: () => {
      fail = false;
    },
  };
}

test('a failed directory read shows an error and prevents saving or adding over an empty list', async (t) => {
  const h = await mount(t);
  const alerts = () => h.nodes().filter((node) => node.props?.role === 'alert');
  assert.equal(alerts().length, 1);
  assert.match(text(alerts()[0]), /读取目录失败/);
  assert.equal(
    h.nodes().some((node) => text(node).includes('尚未添加目录')),
    false,
    'a failed read is not the empty directory state',
  );
  const button = (label) =>
    h.nodes().find((node) => {
      if (node.type !== 'button') return false;
      const value = text(node).trim();
      const aria = node.props?.['aria-label'];
      return value === label || aria === label || (label === '添加' && value.includes('添加'));
    });
  assert.equal(button('保存').props.disabled, true);
  assert.equal(button('添加').props.disabled, true);
  h.succeed();
  const retry = button('重试');
  assert.ok(retry);
  await retry.props.onClick();
  await h.flush();
  assert.equal(alerts().length, 0);
  assert.equal(button('保存').props.disabled, false);
  assert.equal(button('添加').props.disabled, false);
  assert.ok(
    h
      .nodes()
      .some((node) => node.type?.name === 'VTextField' && node.props.modelValue === 'Existing'),
    'the loaded directory row renders after retry',
  );
});

test('directory cards share one transfer-types request per load', async (t) => {
  const h = await mount(t, { fail: false, realTransferTypes: true });
  await h.flush();
  assert.equal(
    h.requests.filter((path) => path === '/directories/transfer-types').length,
    1,
    'the fixed DirectoryCard contract asks twice per card; the manager must share the request',
  );
  assert.equal(
    h.nodes().some((node) => node.props?.items?.length === 2),
    true,
    'the shared response still populates the mode choices',
  );
});
