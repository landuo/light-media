import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import {
  createDialogFocusStack,
  dialogFocusables,
  dialogTabDestination,
  handleDialogKeydown,
} from '../src/features/modal-focus.ts';

function element(name, attrs = {}) {
  return {
    name,
    disabled: !!attrs.disabled,
    hidden: !!attrs.hidden,
    insideHidden: !!attrs.insideHidden,
    focused: false,
    hasAttribute(key) {
      return (key === 'hidden' && this.hidden) || (key === 'aria-hidden' && !!attrs.ariaHidden);
    },
    getAttribute(key) {
      if (key === 'aria-hidden') return attrs.ariaHidden ? 'true' : null;
      return null;
    },
    closest(selector) {
      return this.insideHidden && selector.includes('hidden') ? {} : null;
    },
    focus() {
      this.focused = true;
      focused = this;
    },
  };
}

let focused;
function container(elements) {
  return { querySelectorAll: () => elements };
}
function key(key, extra = {}) {
  return {
    key,
    shiftKey: false,
    target: null,
    defaultPrevented: false,
    prevented: 0,
    preventDefault() {
      this.prevented++;
    },
    ...extra,
  };
}

test('focus trap keeps Tab and Shift+Tab inside the dialog boundaries', () => {
  const first = element('first');
  const middle = element('middle');
  const last = element('last');
  const outside = element('outside');
  const root = container([first, middle, last]);

  assert.deepEqual(dialogFocusables(root), [first, middle, last]);
  assert.equal(dialogTabDestination(root, false, first), null);
  assert.equal(dialogTabDestination(root, false, middle), null);
  assert.equal(dialogTabDestination(root, false, last), first);
  assert.equal(dialogTabDestination(root, true, first), last);
  assert.equal(dialogTabDestination(root, true, middle), null);
  assert.equal(dialogTabDestination(root, false, outside), first);
  assert.equal(dialogTabDestination(root, true, outside), last);

  const wrapForward = key('Tab', { target: last });
  handleDialogKeydown(wrapForward, root, () => {});
  assert.equal(wrapForward.prevented, 1);
  assert.equal(focused, first);
  const wrapBackward = key('Tab', { target: first, shiftKey: true });
  handleDialogKeydown(wrapBackward, root, () => {});
  assert.equal(wrapBackward.prevented, 1);
  assert.equal(focused, last);
  const normal = key('Tab', { target: middle });
  handleDialogKeydown(normal, root, () => {});
  assert.equal(normal.prevented, 0, 'middle tabbing is left to the browser');
});

test('focus trap skips disabled and hidden controls and ignores empty dialogs', () => {
  const hidden = element('hidden', { hidden: true });
  const nested = element('nested', { insideHidden: true });
  const disabled = element('disabled', { disabled: true });
  const visible = element('visible');
  const root = container([hidden, nested, disabled, visible]);
  assert.deepEqual(dialogFocusables(root), [visible]);
  assert.equal(
    dialogTabDestination(root, false, visible),
    visible,
    'a sole control wraps to itself',
  );
  assert.equal(dialogTabDestination(container([]), false, null), null);
  assert.equal(dialogTabDestination(null, false, null), null);
});

test('Escape closes once unless another handler already consumed the key', () => {
  let closed = 0;
  const root = container([]);
  const escape = key('Escape');
  handleDialogKeydown(escape, root, () => closed++);
  assert.equal(closed, 1);
  assert.equal(escape.prevented, 1);
  const consumed = key('Escape', { defaultPrevented: true });
  handleDialogKeydown(consumed, root, () => closed++);
  assert.equal(closed, 1);
  assert.equal(consumed.prevented, 0);
  const letter = key('Enter');
  handleDialogKeydown(letter, root, () => closed++);
  assert.equal(closed, 1);
});

test('custom import and CookieCloud dialogs bind the shared focus containment', () => {
  for (const name of ['SiteImportDialog.vue', 'CookieCloudSyncDialog.vue']) {
    const source = readFileSync(new URL('../src/components/' + name, import.meta.url), 'utf8');
    assert.match(source, /useDialogFocus\(close\)/);
    assert.match(source, /<section[\s\S]*?ref="dialog"[\s\S]*?role="dialog"[\s\S]*?tabindex="-1"/);
  }
  const importSource = readFileSync(
    new URL('../src/components/SiteImportDialog.vue', import.meta.url),
    'utf8',
  );
  assert.equal(importSource.includes('keydown.esc.stop'), false, 'one Escape path only');
});

test('FileManager operation, scrape, and recognition dialogs use the dynamic focus helper', () => {
  const source = readFileSync(
    new URL('../src/components/FileManager.vue', import.meta.url),
    'utf8',
  );
  assert.match(source, /useDialogFocusWhen\(/);
  assert.match(source, /ref="operationDialog"/);
  assert.match(source, /ref="scrapeDialog"/);
  assert.match(source, /ref="recognitionDialog"/);
  assert.match(source, /function closeOperation\(\) \{\s*if \(!operationBusy\.value\) operation\.value = ''/);
});

test('SiteManager edit, delete, and statistics dialogs use the dynamic focus helper', () => {
  const source = readFileSync(
    new URL('../src/components/SiteManager.vue', import.meta.url),
    'utf8',
  );
  assert.match(source, /useDialogFocusWhen\(/);
  assert.match(source, /ref="editorDialog"/);
  assert.match(source, /ref="deleteDialog"/);
  assert.match(source, /ref="statisticsDialog"/);
  assert.match(source, /function closeEditor\(\) \{\s*if \(!saving\.value\) editing\.value = null/);
});

test('Subscriptions editor and update details use the dynamic focus helper', () => {
  const source = readFileSync(
    new URL('../src/components/Subscriptions.vue', import.meta.url),
    'utf8',
  );
  assert.match(source, /useDialogFocusWhen\(/);
  assert.match(source, /ref="editorDialog"/);
  assert.match(source, /ref="eventDialog"/);
  assert.equal(source.includes('@keydown.esc="closeEditor"'), false, 'one Escape path only');
});

test('ReorganizeDialog and its media selector share the focus stack', () => {
  const source = readFileSync(
    new URL('../src/components/ReorganizeDialog.vue', import.meta.url),
    'utf8',
  );
  assert.match(source, /useDialogFocus\(close\)/);
  assert.match(source, /useDialogFocusWhen\(\s*\(\) => picker\.value/);
  assert.match(source, /ref="dialog"/);
  assert.match(source, /ref="mediaDialog"/);
  assert.match(source, /tabindex="-1"/);
});

test('PathPicker uses the dynamic focus helper for its teleported dialog', () => {
  const source = readFileSync(new URL('../src/components/PathPicker.vue', import.meta.url), 'utf8');
  assert.match(source, /useDialogFocusWhen\(\(\) => opened\.value, close\)/);
  assert.match(source, /<section[\s\S]*?ref="dialog"[\s\S]*?role="dialog"[\s\S]*?tabindex="-1"/);
});

test('download review, add-download, site-resource, and multi-season dialogs share the focus stack', () => {
  for (const [name, root] of [
    ['DownloadReview.vue', '<section'],
    ['SiteResourceDialog.vue', '<section'],
    ['AddDownloadDialog.vue', '<form'],
    ['MultiSeasonSubscribe.vue', '<section'],
  ]) {
    const source = readFileSync(new URL('../src/components/' + name, import.meta.url), 'utf8');
    assert.match(source, /useDialogFocus\(close\)/, name);
    assert.match(source, /ref="dialog"/, name);
    assert.match(source, /tabindex="-1"/, name);
    assert.match(source, new RegExp(root + '[\\s\\S]*?role="dialog"'), name);
  }
  const add = readFileSync(
    new URL('../src/components/AddDownloadDialog.vue', import.meta.url),
    'utf8',
  );
  assert.match(add, /function close\(\) \{\s*if \(!busy\.value\) emit\('close'\)/);
  const resource = readFileSync(
    new URL('../src/components/SiteResourceDialog.vue', import.meta.url),
    'utf8',
  );
  assert.match(resource, /function close\(\) \{\s*if \(active\.value\) return;\s*emit\('close'\)/);
  const multi = readFileSync(
    new URL('../src/components/MultiSeasonSubscribe.vue', import.meta.url),
    'utf8',
  );
  assert.match(multi, /function close\(\) \{\s*if \(!running\.value\) emit\('close', completed\.value > 0\)/);
  assert.equal(multi.includes("emit('close', completed > 0)"), false, 'all close paths use guarded close');
});

function focusableContainer(name) {
  const button = {
    name,
    focused: false,
    focus() {
      focused = this;
      focusedElement = this;
    },
  };
  return {
    name,
    button,
    contains(child) {
      return child === button;
    },
    focus() {
      focusedElement = this;
    },
  };
}
let focusedElement;

test('the dialog stack lets only the top dialog close or trap Tab', () => {
  const stack = createDialogFocusStack();
  const page = {
    name: 'page',
    focus() {
      focusedElement = this;
    },
  };
  const outer = focusableContainer('outer');
  const inner = focusableContainer('inner');
  let outerClosed = 0;
  let innerClosed = 0;
  focusedElement = page;
  const outerEntry = stack.open(outer, () => outerClosed++, page);
  const innerEntry = stack.open(inner, () => innerClosed++);
  assert.equal(stack.depth(), 2);

  const escape = key('Escape');
  stack.keydown(escape);
  assert.equal(innerClosed, 1);
  assert.equal(outerClosed, 0, 'only the top dialog answers Escape');
  assert.equal(escape.prevented, 1);

  stack.close(innerEntry);
  assert.equal(stack.depth(), 1);
  assert.equal(focusedElement, outer, 'closing the inner dialog restores focus into the outer');

  const outerEscape = key('Escape');
  stack.keydown(outerEscape);
  assert.equal(outerClosed, 1);
  assert.equal(outerEscape.prevented, 1);

  stack.close(outerEntry);
  assert.equal(stack.depth(), 0);
  assert.equal(focusedElement, page, 'closing the last dialog restores the original trigger');
});

test('a dialog stack restores the page trigger even when the parent unmounts first', () => {
  const stack = createDialogFocusStack();
  const page = {
    name: 'page',
    focus() {
      focusedElement = this;
    },
  };
  const outer = focusableContainer('outer');
  const inner = focusableContainer('inner');
  focusedElement = page;
  const outerEntry = stack.open(outer, () => {}, page);
  const innerEntry = stack.open(inner, () => {});
  stack.close(outerEntry);
  assert.equal(stack.depth(), 1);
  stack.close(innerEntry);
  assert.equal(stack.depth(), 0);
  assert.equal(focusedElement, page);
});
