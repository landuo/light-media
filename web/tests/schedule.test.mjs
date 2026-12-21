import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { parse, compileScript } from '@vue/compiler-sfc';
import ts from 'typescript';
import * as vue from 'vue';

const { descriptor } = parse(
  readFileSync(new URL('../src/components/Schedule.vue', import.meta.url), 'utf8'),
);
const compiled = ts.transpileModule(
  compileScript(descriptor, { id: 'schedule', inlineTemplate: true }).content,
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

function model() {
  return {
    source: 'metadata',
    mode: 'follow',
    rule: 'weekly',
    time: '08:00',
    start_date: '',
    timezone: 'Asia/Shanghai',
    every_days: 7,
    weekdays: [1, 3],
    interval_minutes: 30,
    wait_minutes: 0,
    window_hours: 6,
    active_minutes: 30,
    fallback_minutes: 1440,
    exceptions: [],
  };
}

async function mount(t, previewApi) {
  const requests = [];
  const module = { exports: {} };
  const components = new Proxy({}, { get: (_, key) => ({ name: String(key) }) });
  new Function('require', 'exports', compiled)((name) => {
    if (name === 'vue') return { ...vue };
    if (name.startsWith('vuetify/')) return components;
    if (name === '../api')
      return {
        api: async (path, body) => {
          requests.push({ path, body });
          return previewApi(body);
        },
        action: async (fn) => fn(),
        date: (value) => String(value),
      };
    throw new Error('unexpected dependency ' + name);
  }, module.exports);
  const scope = vue.effectScope();
  const state = vue.reactive({ model: model() });
  const render = scope.run(() => module.exports.default.setup(state, { expose() {}, emit() {} }));
  const flush = async () => {
    for (let i = 0; i < 8; i++) await Promise.resolve();
    await vue.nextTick();
  };
  t.after(() => scope.stop());
  const nodes = () => collect(render({}, []));
  return { state, nodes, flush, requests };
}

test('weekday buttons expose aria-pressed and keep their toggle state', async (t) => {
  const h = await mount(t, async () => ({}));
  const weekday = (label) =>
    h.nodes().find((node) => node.type === 'button' && text(node).trim() === label);
  for (const [label, expected] of [
    ['周日', false],
    ['周一', true],
    ['周二', false],
    ['周三', true],
  ]) {
    assert.equal(weekday(label).props['aria-pressed'], expected, label);
    assert.equal(weekday(label).props.type, 'button');
  }
  weekday('周二').props.onClick();
  await vue.nextTick();
  assert.equal(weekday('周二').props['aria-pressed'], true);
  assert.deepEqual(h.state.model.weekdays, [1, 3, 2]);
  weekday('周一').props.onClick();
  await vue.nextTick();
  assert.equal(weekday('周一').props['aria-pressed'], false);
  assert.deepEqual(h.state.model.weekdays, [3, 2]);
});

test('preview ignores repeated clicks while a preview request is pending', async (t) => {
  let resolvePreview;
  const h = await mount(
    t,
    () =>
      new Promise((resolve) => {
        resolvePreview = resolve;
      }),
  );
  const previewButton = () =>
    h
      .nodes()
      .find(
        (node) =>
          node.type === 'button' &&
          (text(node).includes('预览接下来更新时间') || text(node).includes('正在计算')),
      );
  const button = previewButton();
  const first = button.props.onClick();
  await vue.nextTick();
  assert.equal(h.requests.length, 1);
  assert.equal(previewButton().props.disabled, true);
  assert.match(text(previewButton()), /正在计算/);
  previewButton().props.onClick();
  previewButton().props.onClick();
  await vue.nextTick();
  assert.equal(h.requests.length, 1, 'repeated clicks while pending do not send another request');
  resolvePreview({
    note: '接下来 7 天',
    next_checks: ['2026-12-22T00:00:00Z'],
    expected_updates: [],
  });
  await first;
  await h.flush();
  assert.equal(previewButton().props.disabled, false);
  assert.match(text(previewButton()), /预览接下来更新时间/);
  assert.match(h.nodes().map(text).join(' '), /接下来 7 天/);
});
