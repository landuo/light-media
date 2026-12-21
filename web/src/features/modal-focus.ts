import { nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue';

const FOCUSABLE_SELECTOR = [
  'a[href]',
  'area[href]',
  'button:not([disabled])',
  'input:not([disabled]):not([type="hidden"])',
  'select:not([disabled])',
  'textarea:not([disabled])',
  'iframe',
  '[tabindex]:not([tabindex="-1"])',
  '[contenteditable="true"]',
].join(',');

function isHidden(element: HTMLElement) {
  if (element.hasAttribute('hidden') || element.getAttribute('aria-hidden') === 'true') return true;
  return !!element.closest?.('[hidden], [aria-hidden="true"], [inert]');
}

export function dialogFocusables(container: HTMLElement | null): HTMLElement[] {
  if (!container?.querySelectorAll) return [];
  return [...container.querySelectorAll<HTMLElement>(FOCUSABLE_SELECTOR)].filter(
    (element) => !isHidden(element) && !(element as HTMLButtonElement).disabled,
  );
}

// Only boundary Tab presses are intercepted; ordinary in-dialog tabbing keeps
// native browser order. An active element outside the dialog is pulled back in.
export function dialogTabDestination(
  container: HTMLElement | null,
  shiftKey: boolean,
  active: EventTarget | null,
): HTMLElement | null {
  const focusables = dialogFocusables(container);
  if (!focusables.length) return null;
  const index = active ? focusables.indexOf(active as HTMLElement) : -1;
  if (index < 0) return shiftKey ? focusables.at(-1)! : focusables[0]!;
  if (shiftKey) return index === 0 ? focusables.at(-1)! : null;
  return index === focusables.length - 1 ? focusables[0]! : null;
}

export function handleDialogKeydown(
  event: KeyboardEvent,
  container: HTMLElement | null,
  close: () => void,
) {
  if (event.key === 'Escape' && !event.defaultPrevented) {
    event.preventDefault();
    close();
    return;
  }
  if (event.key !== 'Tab' || !container) return;
  const target = dialogTabDestination(container, event.shiftKey, event.target);
  if (target && target !== event.target) {
    event.preventDefault();
    target.focus();
  }
}

type FocusEntry = {
  container: HTMLElement | null;
  close: () => void;
  previous: HTMLElement | null;
};

function focusIfConnected(target: HTMLElement | null | undefined) {
  if (!target || target.isConnected === false || typeof target.focus !== 'function') return;
  target.focus();
}

// A small stack so nested custom dialogs (for example SiteResourceDialog ->
// AddDownloadDialog) only let the top dialog answer Esc/Tab, and closing an
// inner dialog returns focus into the dialog below it.
export function createDialogFocusStack() {
  const entries: FocusEntry[] = [];
  let returnFocus: HTMLElement | null = null;
  function open(
    container: HTMLElement | null,
    close: () => void,
    previous: HTMLElement | null = null,
  ) {
    if (!entries.length) returnFocus = previous;
    const entry: FocusEntry = { container, close, previous };
    entries.push(entry);
    return entry;
  }
  function close(entry: FocusEntry) {
    const index = entries.indexOf(entry);
    if (index < 0) return;
    const wasTop = index === entries.length - 1;
    entries.splice(index, 1);
    if (!entries.length) {
      const target = returnFocus;
      returnFocus = null;
      focusIfConnected(target);
      return;
    }
    if (!wasTop) return;
    const top = entries.at(-1)!;
    if (entry.previous && top.container?.contains?.(entry.previous))
      focusIfConnected(entry.previous);
    else focusIfConnected(top.container);
  }
  function keydown(event: KeyboardEvent) {
    const top = entries.at(-1);
    if (top) handleDialogKeydown(event, top.container, top.close);
  }
  return { open, close, keydown, depth: () => entries.length };
}

const dialogStack = createDialogFocusStack();

// Minimal keyboard containment for custom (non-Vuetify) modals: focus the
// dialog container on mount, trap Tab at both ends, close on Escape, and restore
// the previously focused element (or the dialog below) on unmount.
export function useDialogFocus(close: () => void) {
  const dialog = ref<HTMLElement>();
  let entry: FocusEntry | undefined;
  let listening = false;
  function onKeydown(event: KeyboardEvent) {
    dialogStack.keydown(event);
  }
  onMounted(() => {
    if (typeof document === 'undefined') return;
    const previous = (document.activeElement as HTMLElement | null) || null;
    entry = dialogStack.open(dialog.value ?? null, close, previous);
    document.addEventListener('keydown', onKeydown);
    listening = true;
    void nextTick(() => {
      const container = dialog.value;
      if (!container || typeof container.focus !== 'function') return;
      if (previous && container.contains?.(previous)) return;
      container.focus();
    });
  });
  onBeforeUnmount(() => {
    if (listening && typeof document !== 'undefined')
      document.removeEventListener('keydown', onKeydown);
    listening = false;
    if (entry) {
      dialogStack.close(entry);
      entry = undefined;
    }
  });
  return { dialog };
}

// Dynamic variant for dialogs rendered conditionally inside an always-mounted
// component (for example a Teleport opened from a path input). The stack entry
// exists only while `open()` is true, and the container is attached after the
// first render tick.
export function useDialogFocusWhen(open: () => boolean, close: () => void) {
  const dialog = ref<HTMLElement>();
  let entry: FocusEntry | undefined;
  let listening = false;
  function onKeydown(event: KeyboardEvent) {
    dialogStack.keydown(event);
  }
  function leave() {
    if (listening && typeof document !== 'undefined')
      document.removeEventListener('keydown', onKeydown);
    listening = false;
    if (entry) {
      dialogStack.close(entry);
      entry = undefined;
    }
  }
  function enter() {
    if (entry || typeof document === 'undefined') return;
    const previous = (document.activeElement as HTMLElement | null) || null;
    entry = dialogStack.open(dialog.value ?? null, close, previous);
    document.addEventListener('keydown', onKeydown);
    listening = true;
    void nextTick(() => {
      const container = dialog.value;
      if (!container || !entry) return;
      entry.container = container;
      if (previous && container.contains?.(previous)) return;
      if (typeof container.focus === 'function') container.focus();
    });
  }
  onMounted(() => {
    watch(
      open,
      (value) => {
        if (value) enter();
        else leave();
      },
      { immediate: true },
    );
  });
  onBeforeUnmount(leave);
  return { dialog };
}
