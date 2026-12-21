<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue';
import { api, errorText, go, refreshSettings } from '../api';
import { useDialogFocus } from '../features/modal-focus';
import AppIcon from './AppIcon.vue';

const emit = defineEmits<{ close: []; finished: [] }>();
const configured = ref(false),
  local = ref(false),
  host = ref(''),
  interval = ref(1440),
  loading = ref(true),
  error = ref(''),
  jobId = ref(''),
  job = ref<any>(null),
  events = ref<any[]>([]),
  busy = ref(false);
let timer: ReturnType<typeof setInterval> | undefined,
  polling = false,
  disposed = false,
  // True while a non-terminal sync job should keep being polled. The interval
  // is only armed while the page is visible; hiding pauses network reads and
  // returning polls immediately before re-arming the 1.2s cadence.
  watching = false;

const intervalText = computed(
  () =>
    ({
      60: '每小时',
      360: '每 6 小时',
      720: '每 12 小时',
      1440: '每天',
      10080: '每周',
      43200: '每月',
      0: '从不',
    })[interval.value] || `${interval.value} 分钟`,
);
const running = computed(() => job.value && ['queued', 'running'].includes(job.value.job?.state));
const terminal = computed(
  () => job.value && ['succeeded', 'failed', 'cancelled'].includes(job.value.job?.state),
);
const statusText = computed(() => {
  const state = job.value?.job?.state;
  if (state === 'queued') return '同步任务已排队，等待后台执行…';
  if (state === 'running') return '正在同步 CookieCloud 站点…';
  if (state === 'succeeded') return '同步完成';
  if (state === 'failed') return job.value?.job?.error_message || '同步失败';
  if (state === 'cancelled') return '同步已取消';
  return '准备同步';
});

async function load() {
  loading.value = true;
  error.value = '';
  try {
    const settings = await refreshSettings();
    configured.value = !!settings.cookiecloud_key && !!settings.cookiecloud_password;
    local.value = settings.cookiecloud_enable_local === true;
    host.value = settings.cookiecloud_host || 'https://movie-pilot.org/cookiecloud';
    interval.value = settings.cookiecloud_interval ?? 1440;
  } catch (e) {
    error.value = errorText(e);
  } finally {
    loading.value = false;
  }
}

function pageHidden() {
  return typeof document !== 'undefined' && document.hidden;
}

async function start() {
  if (busy.value || running.value) return;
  busy.value = true;
  error.value = '';
  job.value = null;
  events.value = [];
  watching = false;
  stopPolling();
  try {
    const result = await api('/sites/cookiecloud/sync', {});
    if (!result?.job_id) throw new Error('服务未返回同步任务');
    jobId.value = result.job_id;
    await poll();
    if (!disposed && running.value) {
      watching = true;
      armTimer();
    }
  } catch (e) {
    error.value = errorText(e);
    jobId.value = '';
  } finally {
    busy.value = false;
  }
}

async function poll() {
  if (!jobId.value || polling || disposed) return;
  polling = true;
  try {
    const detail = await api('/jobs/' + encodeURIComponent(jobId.value));
    if (disposed) return;
    job.value = detail;
    events.value = Array.isArray(detail.events) ? detail.events.slice(-40) : [];
    if (terminal.value) {
      watching = false;
      stopPolling();
      if (job.value.job?.state === 'succeeded') emit('finished');
    }
  } catch (e) {
    if (!disposed) error.value = errorText(e);
    watching = false;
    stopPolling();
  } finally {
    polling = false;
  }
}

function stopPolling() {
  if (timer) clearInterval(timer);
  timer = undefined;
}

function armTimer() {
  stopPolling();
  if (!watching || disposed || pageHidden()) return;
  timer = setInterval(() => {
    void poll();
  }, 1200);
}

async function resumePolling() {
  if (disposed || pageHidden() || !watching) return;
  stopPolling();
  await poll();
  if (watching && !disposed && !pageHidden()) armTimer();
}

function visibilityChanged() {
  if (pageHidden()) {
    // Keep watching the running job; only the network timer is paused.
    stopPolling();
    return;
  }
  void resumePolling();
}

function restart() {
  watching = false;
  stopPolling();
  jobId.value = '';
  job.value = null;
  events.value = [];
  error.value = '';
  void start();
}

function close() {
  disposed = true;
  watching = false;
  stopPolling();
  emit('close');
}
const { dialog } = useDialogFocus(close);

onMounted(() => {
  if (typeof document !== 'undefined')
    document.addEventListener('visibilitychange', visibilityChanged);
  void load();
});
onBeforeUnmount(() => {
  disposed = true;
  watching = false;
  stopPolling();
  if (typeof document !== 'undefined')
    document.removeEventListener('visibilitychange', visibilityChanged);
});
</script>
<template>
  <div class="cc-backdrop" @click.self="close">
    <section
      ref="dialog"
      class="cc-dialog"
      role="dialog"
      aria-modal="true"
      aria-label="从 CookieCloud 同步站点"
      tabindex="-1"
    >
      <header>
        <div class="cc-heading">
          <AppIcon name="cloud" />
          <div>
            <h2>从 CookieCloud 同步</h2>
            <small>同步站点 Cookie，并为受支持的站点新增记录</small>
          </div>
        </div>
        <button class="icon-button" aria-label="关闭 CookieCloud 同步" @click="close">
          <AppIcon name="close" />
        </button>
      </header>
      <div class="cc-body">
        <p v-if="error" class="error-box" role="alert">{{ error }}</p>
        <p v-if="loading" role="status">正在读取站点同步设置…</p>
        <template v-else-if="!configured">
          <p>尚未配置 CookieCloud 用户 KEY 或端对端加密密码，无法同步站点。</p>
          <p class="hint">请在「设置 → 系统 → 站点同步」中填写 CookieCloud 参数。</p>
        </template>
        <template v-else>
          <dl class="cc-summary">
            <div>
              <dt>服务</dt>
              <dd>{{ local ? '本地 CookieCloud 服务器' : host }}</dd>
            </div>
            <div>
              <dt>自动同步</dt>
              <dd>{{ intervalText }}</dd>
            </div>
            <div>
              <dt>用户 KEY</dt>
              <dd>已配置</dd>
            </div>
          </dl>
          <template v-if="!jobId">
            <p>
              保存配置后点「开始同步」。连接正常的站点保留原 Cookie；连接失效的站点更新
              Cookie；目录内已支持且登录验证通过的新站点会加入站点管理。
            </p>
            <p class="hint">
              同步不会删除已有站点，也不会向 API Key 站点写入可用凭据；黑名单只阻止新增。
            </p>
          </template>
          <template v-else>
            <p class="cc-status" role="status">{{ statusText }}</p>
            <progress v-if="running" />
            <ul v-if="events.length" class="cc-events">
              <li v-for="(entry, index) in events" :key="index" :class="entry.level?.toLowerCase()">
                <span>{{ entry.message }}</span>
              </li>
            </ul>
          </template>
        </template>
      </div>
      <footer>
        <button v-if="!configured && !loading" class="primary" @click="go('settings?tab=system')">
          前往设置
        </button>
        <button @click="close">{{ running ? '关闭（后台继续）' : '关闭' }}</button>
        <button
          v-if="configured && !jobId"
          class="primary"
          :disabled="busy || loading"
          @click="start"
        >
          开始同步
        </button>
        <button v-else-if="terminal" class="primary" :disabled="busy" @click="restart">
          再次同步
        </button>
      </footer>
    </section>
  </div>
</template>
<style scoped>
.cc-backdrop {
  position: fixed;
  inset: 0;
  z-index: 210;
  display: grid;
  place-items: center;
  padding: 20px;
  background: color-mix(in srgb, var(--text) 50%, transparent);
}
.cc-dialog {
  width: min(680px, 100%);
  max-height: calc(100dvh - 40px);
  display: flex;
  flex-direction: column;
  border-radius: 8px;
  border: 1px solid var(--line);
  background: var(--surface);
  box-shadow: var(--shadow);
}
header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 16px;
  padding: 12px 24px;
  border-bottom: 1px solid var(--line);
}
h2 {
  margin: 0 0 4px;
  font-size: 20px;
  font-weight: 500;
}
small {
  color: var(--muted);
}
.cc-heading {
  display: flex;
  align-items: center;
  gap: 12px;
  min-width: 0;
}
.cc-heading > .app-icon {
  width: 24px;
  height: 24px;
  flex: none;
}
.cc-body {
  padding: 24px;
  overflow: auto;
}
.cc-summary {
  display: grid;
  gap: 10px;
  margin: 0 0 18px;
  padding: 14px 16px;
  border: 1px solid var(--line);
  border-radius: 8px;
}
.cc-summary > div {
  display: flex;
  gap: 12px;
}
.cc-summary dt {
  min-width: 74px;
  color: var(--muted);
}
.cc-summary dd {
  margin: 0;
  overflow-wrap: anywhere;
}
.cc-status {
  padding: 13px 15px;
  border: 1px solid var(--line);
  background: color-mix(in srgb, var(--accent-soft) 50%, var(--surface));
  border-radius: 8px;
}
progress {
  width: 100%;
  height: 8px;
  accent-color: var(--accent);
  border-radius: 5px;
}
.cc-events {
  list-style: none;
  padding: 0;
  margin: 12px 0 0;
  border: 1px solid var(--line);
  border-radius: 8px;
  overflow: hidden;
}
.cc-events li {
  padding: 10px 14px;
  border-bottom: 1px solid var(--line);
  font-size: 13px;
  overflow-wrap: anywhere;
}
.cc-events li:last-child {
  border: 0;
}
.cc-events li.warn {
  color: var(--danger);
}
footer {
  display: flex;
  justify-content: flex-end;
  gap: 10px;
  padding: 12px 24px;
  border-top: 1px solid var(--line);
}
@media (max-width: 600px) {
  .cc-backdrop {
    padding: 0;
  }
  .cc-dialog {
    width: 100%;
    height: 100dvh;
    max-height: 100dvh;
    border-radius: 0;
  }
  header,
  footer {
    padding: 14px 16px;
  }
  .cc-body {
    padding: 16px;
  }
}
</style>
