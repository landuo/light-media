// Plugin configuration is edited from several dialogs. A save in one browser
// tab can change another tab's form (MergeSiteSwitch writes its installed
// peers, for example), so announce successful saves across tabs. A clean open
// dialog reloads its form; dirty dialogs keep the operator's unsaved edits.
type PluginConfigSaved = { instance_id: string; at: number };

function channelName() {
  return `light-media-plugin-config:${window.location.origin}${window.location.pathname}`;
}

function isPluginConfigSaved(value: unknown): value is PluginConfigSaved {
  return !!value && typeof value === "object" && typeof (value as any).at === "number";
}

export function announcePluginConfigSaved(instanceID: string) {
  const payload: PluginConfigSaved = { instance_id: instanceID, at: Date.now() };
  try {
    if (typeof BroadcastChannel !== "undefined") {
      const channel = new BroadcastChannel(channelName());
      channel.postMessage(payload);
      channel.close();
      return;
    }
  } catch {
    // Fall back to the storage event below.
  }
  try {
    localStorage.setItem(channelName(), JSON.stringify(payload));
  } catch {
    /* Storage can be disabled; an open dialog simply keeps its last value. */
  }
}

export function onPluginConfigChanged(handler: () => void): () => void {
  let channel: BroadcastChannel | undefined;
  const onMessage = (event: MessageEvent) => {
    if (isPluginConfigSaved(event.data)) handler();
  };
  const onStorage = (event: StorageEvent) => {
    if (event.key !== channelName()) return;
    try {
      if (isPluginConfigSaved(JSON.parse(event.newValue || "null"))) handler();
    } catch {
      /* Ignore malformed values written by another script. */
    }
  };
  try {
    if (typeof BroadcastChannel !== "undefined") {
      channel = new BroadcastChannel(channelName());
      channel.addEventListener("message", onMessage);
    }
  } catch {
    channel = undefined;
  }
  window.addEventListener("storage", onStorage);
  return () => {
    channel?.close();
    window.removeEventListener("storage", onStorage);
  };
}
