<script setup lang="ts">
import {
  ref,
  shallowRef,
  markRaw,
  computed,
  onMounted,
  onUnmounted,
  type Component,
} from "vue";
import { useDisplay } from "vuetify";
import { VDialog } from "vuetify/components/VDialog";
import { VCard, VCardText, VCardActions } from "vuetify/components/VCard";
import { VDivider } from "vuetify/components/VDivider";
import { VBtn } from "vuetify/components/VBtn";
import { VAlert } from "vuetify/components/VAlert";
import { VProgressLinear } from "vuetify/components/VProgressLinear";
import { api, errorText, toast } from "../api";
import {
  pluginFormIssues,
  type PluginFormNode,
  type PluginCard,
} from "../features/plugin-forms";
import { VSpacer } from "vuetify/components/VGrid";
import PluginDialogCloseBtn from "./PluginDialogCloseBtn.vue";
import PluginFormRenderer from "./PluginFormRenderer.vue";
import { loadPluginRemote } from "../features/plugin-federation";
import { createPluginRemoteAPI } from "../features/plugin-remote-api";
type PluginConfigSaved = { instance_id: string; at: number };
function pluginConfigChannelName() {
  return `light-media-plugin-config:${window.location.origin}${window.location.pathname}`;
}
function isPluginConfigSaved(value: unknown): value is PluginConfigSaved {
  return !!value && typeof value === "object" && typeof (value as any).at === "number";
}
function announcePluginConfigSaved(instanceID: string) {
  if (typeof window === "undefined") return;
  const payload: PluginConfigSaved = { instance_id: instanceID, at: Date.now() };
  try {
    if (typeof BroadcastChannel !== "undefined") {
      const channel = new BroadcastChannel(pluginConfigChannelName());
      channel.postMessage(payload);
      channel.close();
      return;
    }
  } catch {
    // Fall back to the storage event below.
  }
  try {
    if (typeof localStorage !== "undefined")
      localStorage.setItem(pluginConfigChannelName(), JSON.stringify(payload));
  } catch {
    /* Storage can be disabled; an open dialog simply keeps its last value. */
  }
}
function onPluginConfigChanged(handler: () => void): () => void {
  if (typeof window === "undefined") return () => {};
  let channel: BroadcastChannel | undefined;
  const onMessage = (event: MessageEvent) => {
    if (isPluginConfigSaved(event.data)) handler();
  };
  const onStorage = (event: StorageEvent) => {
    if (event.key !== pluginConfigChannelName()) return;
    try {
      if (isPluginConfigSaved(JSON.parse(event.newValue || "null"))) handler();
    } catch {
      /* Ignore malformed values written by another script. */
    }
  };
  try {
    if (typeof BroadcastChannel !== "undefined") {
      channel = new BroadcastChannel(pluginConfigChannelName());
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

const props = defineProps<{ plugin: PluginCard }>();
const emit = defineEmits<{ close: []; saved: []; switch: []; changed: [] }>();
const display = useDisplay();
const renderMode = ref<"vuetify" | "vue">("vuetify");
const remote = shallowRef<Component>();
const remoteMaxWidth = ref<string>();
const controller = new AbortController();
const remoteAPI = shallowRef<ReturnType<typeof createPluginRemoteAPI>>();
let active = true;
let loadedModel = "";
let stopConfigWatch: (() => void) | undefined;
const nodes = ref<PluginFormNode[]>([]),
  model = ref<Record<string, any>>({}),
  revision = ref(0);
const loading = ref(true),
  saving = ref(false),
  error = ref("");
const issues = computed(() => pluginFormIssues(nodes.value));
const base = "/plugins/" + encodeURIComponent(props.plugin.instance_id);
function applyRemoteLayout(layout?: { maxWidth?: unknown }) {
  const width = layout?.maxWidth;
  if (typeof width === "string" && /^\d+(?:\.\d+)?(?:px|rem|em|vw|%)$/.test(width)) {
    const size = Number.parseFloat(width);
    if (Number.isFinite(size) && size > 0) remoteMaxWidth.value = width;
  }
}
function pointerControl(event: MouseEvent): HTMLElement | null {
  if (!(event.target instanceof Element)) return null;
  const control = event.target.closest('button, input[type="checkbox"]');
  if (control instanceof HTMLElement) return control;
  const label = event.target.closest("label");
  return label instanceof HTMLLabelElement &&
    label.control instanceof HTMLInputElement &&
    label.control.type === "checkbox"
    ? label.control
    : null;
}
function keepPointerTarget(event: MouseEvent) {
  // Focus-only hints resize centered dialogs. Keep the pressed control in
  // place until click dispatch, then restore the same normal focus behavior.
  if (event.button === 0 && pointerControl(event)) event.preventDefault();
}
function focusAfterClick(event: MouseEvent) {
  if (event.detail === 0) return;
  const control = pointerControl(event);
  requestAnimationFrame(() => {
    if (control?.isConnected) control.focus({ preventScroll: true });
  });
}
function modelIsClean() {
  return JSON.stringify(model.value) === loadedModel;
}
// A clean open dialog follows saves made from another tab; a form with
// unsaved edits is left alone. This is why MergeSiteSwitch's peer edits
// become visible without closing and reopening the target plugin dialog.
async function load(background = false) {
  if (saving.value) return;
  if (background && (loading.value || renderMode.value !== "vuetify" || !modelIsClean())) return;
  if (!background) loading.value = true;
  try {
    const form = await api(base + "/form", undefined, undefined, controller.signal);
    if (!active) return;
    if (!form || !["vuetify", "vue"].includes(form.render_mode) ||
        !form.model || typeof form.model !== "object" || Array.isArray(form.model) ||
        (form.render_mode === "vuetify" && !Array.isArray(form.conf)))
      throw new Error("插件界面格式无效");
    renderMode.value = form.render_mode;
    nodes.value = form.conf || [];
    model.value = form.model;
    loadedModel = JSON.stringify(model.value);
    revision.value = form.revision;
    if (!background) error.value = "";
    if (renderMode.value === "vue") {
      const { component, descriptor } = await loadPluginRemote(
        props.plugin.instance_id,
        "Config",
        { signal: controller.signal, version: props.plugin.version },
      );
      if (!active) return;
      remoteAPI.value = createPluginRemoteAPI(descriptor.plugin_id, descriptor.instance_id,
        controller.signal, () => emit("changed"));
      remote.value = markRaw(component);
    }
  } catch (e) {
    if (active && !background) error.value = errorText(e);
  } finally {
    if (active && !background) loading.value = false;
  }
}
async function save() {
  if (props.plugin.available === false) {
    error.value = props.plugin.unavailable_reason || "插件暂不可用";
    return;
  }
  if (saving.value || loading.value || issues.value.length) return;
  saving.value = true;
  error.value = "";
  try {
    const accepted = await api(
      base + "/config",
      { revision: revision.value, config: model.value },
      "PUT",
    );
    if (accepted?.success !== true)
      throw new Error(accepted?.message || "插件配置保存失败");
    if (!active) return;
    announcePluginConfigSaved(props.plugin.instance_id);
    toast(props.plugin.name + "配置已保存");
    emit("saved");
  } catch (e) {
    error.value = errorText(e);
  } finally {
    saving.value = false;
  }
}
async function saveRemote(config: Record<string, any>) {
  model.value = config;
  await save();
}
onMounted(() => {
  stopConfigWatch = onPluginConfigChanged(() => {
    if (renderMode.value === "vuetify") void load(true);
  });
  void load();
});
onUnmounted(() => {
  active = false;
  stopConfigWatch?.();
  controller.abort();
});
</script>
<template>
  <VDialog
    :model-value="true"
    scrollable
    :max-width="remoteMaxWidth ?? '60rem'"
    :fullscreen="!display.mdAndUp.value"
    :persistent="saving"
    content-class="plugin-dialog-surface"
    @update:model-value="!saving && emit('close')"
    @mousedown.capture="keepPointerTarget"
    @click.capture="focusAfterClick"
  >
    <VCard
      v-if="renderMode === 'vuetify'"
      :title="`${plugin.name} - 插件配置`"
      class="plugin-config-card"
    >
      <PluginDialogCloseBtn
        :disabled="saving"
        aria-label="关闭配置"
        @click="emit('close')"
      />
      <VDivider />
      <VCardText class="plugin-dialog-content">
        <p v-if="loading" role="status">正在加载配置…</p>
        <VAlert
          v-if="plugin.available === false"
          type="warning"
          variant="tonal"
          class="ma-4"
          >{{ plugin.unavailable_reason || "插件暂不可用" }}</VAlert
        >
        <VAlert
          v-if="error"
          type="error"
          variant="tonal"
          class="plugin-form-error"
          >{{ error }}</VAlert
        >
        <VAlert
          v-for="issue in issues"
          :key="issue"
          type="error"
          variant="tonal"
          >{{ issue }}</VAlert
        >
        <template v-if="!loading && !issues.length">
          <PluginFormRenderer
            v-for="(node, index) in nodes"
            :key="index"
            :node="node"
            :model="model"
            @error="error = $event"
          />
          <p v-if="!nodes.length && !error">此插件没有可配置项</p>
        </template>
      </VCardText>
      <VCardActions class="app-dialog-actions plugin-dialog-actions">
        <VBtn
          v-if="plugin.has_page"
          color="info"
          variant="tonal"
          prepend-icon="mdi-database-eye-outline"
          :disabled="saving"
          @click="emit('switch')"
          >查看数据</VBtn
        >
        <VSpacer />
        <VBtn
          color="primary"
          variant="flat"
          prepend-icon="mdi-content-save"
          class="px-5"
          :loading="saving"
          :disabled="
            plugin.available === false ||
            loading ||
            !!issues.length ||
            (!nodes.length && !!error)
          "
          @click="save()"
          >保存</VBtn
        >
      </VCardActions>
    </VCard>
    <VCard v-else class="plugin-config-card">
      <PluginDialogCloseBtn v-if="!remote || error" :disabled="saving" aria-label="关闭配置" @click="emit('close')" />
      <VCardText class="pa-0">
        <p v-if="loading" class="pa-4" role="status">正在加载配置…</p>
        <VAlert
          v-if="plugin.available === false"
          type="warning"
          variant="tonal"
          class="ma-4"
          >{{ plugin.unavailable_reason || "插件暂不可用" }}</VAlert
        >
        <VAlert v-if="error" type="error" variant="tonal" class="ma-4">{{
          error
        }}</VAlert>
        <VProgressLinear
          v-if="saving"
          indeterminate
          aria-label="正在保存配置"
        />
        <div v-if="remote && !loading" class="plugin-remote-config">
          <component
            :is="remote"
            :initial-config="model"
            :api="remoteAPI"
            @layout="applyRemoteLayout"
            @save="saveRemote"
            @switch="!saving && emit('switch')"
            @close="!saving && emit('close')"
          />
        </div>
      </VCardText>
    </VCard>
  </VDialog>
</template>
