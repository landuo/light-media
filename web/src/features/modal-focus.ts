import { nextTick, onBeforeUnmount, onMounted, ref } from 'vue';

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

// Minimal keyboard containment for custom (non-Vuetify) modals: focus the
// dialog container on mount, trap Tab at both ends, close on Escape, and restore
// the previously focused element on unmount.
export function useDialogFocus(close: () => void) {
  const dialog = ref<HTMLElement>();
  let previous: HTMLElement | null = null;
  let listening = false;
  function onKeydown(event: KeyboardEvent) {
    if (!dialog.value) return;
    handleDialogKeydown(event, dialog.value, close);
  }
  onMounted(() => {
    if (typeof document === 'undefined') return;
    previous = (document.activeElement as HTMLElement | null) || null;
    document.addEventListener('keydown', onKeydown);
    listening = true;
    void nextTick(() => {
      if (!dialog.value || typeof dialog.value.focus !== 'function') return;
      if (previous && dialog.value.contains?.(previous)) return;
      dialog.value.focus();
    });
  });
  onBeforeUnmount(() => {
    if (listening && typeof document !== 'undefined')
      document.removeEventListener('keydown', onKeydown);
    listening = false;
    const target = previous;
    previous = null;
    if (target && target.isConnected !== false && typeof target.focus === 'function')
      target.focus();
  });
  return { dialog };
}
