import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import {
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
