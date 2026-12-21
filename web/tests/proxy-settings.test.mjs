import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { parse, compileScript } from '@vue/compiler-sfc';
import ts from 'typescript';
import * as vue from 'vue';

const { descriptor } = parse(
  readFileSync(new URL('../src/components/ProxySettings.vue', import.meta.url), 'utf8'),
);
const compiled = ts.transpileModule(
  compileScript(descriptor, { id: 'proxy-settings', inlineTemplate: true }).content,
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

async function mount(t, settings) {
  let fail = true;
  const mounted = [];
  const module = { exports: {} };
  const components = new Proxy({}, { get: (_, key) => ({ name: String(key) }) });
  new Function('require', 'exports', compiled)((name) => {
    if (name === 'vue') return { ...vue, onMounted: (fn) => mounted.push(fn) };
    if (name.startsWith('vuetify/')) return components;
    if (name === '../api')
      return {
        api: async () => ({}),
        action: async (fn) => fn(),
        errorText: (error) => error.message,
        refreshSettings: async () => {
          if (fail) throw new Error('读取网络设置失败');
          return settings;
        },
      };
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
    succeed: () => {
      fail = false;
    },
  };
}

const settings = {
  proxy_host: 'http://proxy.invalid:8080',
  trusted_proxies: ['127.0.0.1'],
  secret_state: { proxy_host: true },
  proxy_endpoint: 'proxy.invalid:8080',
};

test('a failed proxy settings read shows an error and does not present an empty editable form', async (t) => {
  const h = await mount(t, settings);
  const alerts = () => h.nodes().filter((node) => node.props?.role === 'alert');
  assert.equal(alerts().length, 1);
  assert.match(text(alerts()[0]), /读取网络设置失败/);
  const field = h.nodes().find((node) => node.type?.name === 'VTextField');
  assert.equal(field.props.disabled, true, 'fields stay locked until settings load');
  const save = h.nodes().find((node) => node.type === 'button' && text(node).trim() === '保存');
  assert.equal(save.props.disabled, true, 'saving an unloaded form could clear the saved proxy');
  h.succeed();
  const retry = h.nodes().find((node) => node.type === 'button' && text(node).trim() === '重试');
  assert.ok(retry);
  await retry.props.onClick();
  await h.flush();
  assert.equal(alerts().length, 0);
  const loaded = h.nodes().find((node) => node.type?.name === 'VTextField');
  assert.equal(loaded.props.modelValue, settings.proxy_host);
  assert.equal(loaded.props.disabled, false);
  assert.equal(
    h.nodes().find((node) => node.type === 'button' && text(node).trim() === '保存').props.disabled,
    false,
  );
});
