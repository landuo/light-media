<script setup lang="ts">
import { computed, onMounted, ref } from 'vue';
import { VThemeProvider } from 'vuetify/components/VThemeProvider';
import { VDialog } from 'vuetify/components/VDialog';
import { VCard, VCardItem, VCardTitle, VCardText } from 'vuetify/components/VCard';
import { VDivider } from 'vuetify/components/VDivider';
import { VBtn } from 'vuetify/components/VBtn';
import { VIcon } from 'vuetify/components/VIcon';
import { action, api, errorText, image } from '../api';
import { exploreImage } from '../features/explore-media';

const props = defineProps<{ type?: string }>();
const emit = defineEmits<{ close: [] }>();
const items = ref<any[]>([]);
const loading = ref(true);
const error = ref('');
const deleting = ref('');

function poster(item: any) {
  const source = item.media_source || 'themoviedb';
  return source === 'themoviedb'
    ? image(item.poster, 'w185')
    : exploreImage({ source }, item.poster, 'w185');
}

function title(item: any) {
  return `${item.name || ''}${item.year ? ' (' + item.year + ')' : ''}${item.type === '电视剧' ? ' 第 ' + (item.season ?? 0) + ' 季' : ''}`;
}
// Build poster URLs and labels once per loaded row instead of on every render.
const rows = computed(() =>
  items.value.map((item) => ({ item, posterURL: poster(item), label: title(item) })),
);

async function load() {
  const query = props.type
    ? '?type=' + encodeURIComponent(props.type) + '&count=100'
    : '?count=100';
  loading.value = true;
  error.value = '';
  try {
    items.value = (await api('/subscriptions/history' + query)) || [];
  } catch (e) {
    error.value = errorText(e);
  } finally {
    loading.value = false;
  }
}

async function remove(item: any) {
  if (deleting.value) return;
  deleting.value = item.id;
  const result = await action(
    () => api('/subscriptions/history/' + encodeURIComponent(item.id), undefined, 'DELETE'),
    '订阅历史已删除',
  );
  if (result !== undefined) items.value = items.value.filter((row) => row.id !== item.id);
  deleting.value = '';
}

onMounted(load);
</script>

<template>
  <VThemeProvider theme="light">
    <VDialog
      :model-value="true"
      scrollable
      max-width="50rem"
      @update:model-value="!$event && emit('close')"
    >
      <VCard>
        <VCardItem>
          <template #prepend><VIcon icon="mdi-history" /></template>
          <VCardTitle>订阅历史</VCardTitle>
          <template #append>
            <VBtn icon variant="text" aria-label="关闭订阅历史" @click="emit('close')">
              <VIcon icon="mdi-close" />
            </VBtn>
          </template>
        </VCardItem>
        <VDivider />
        <VCardText>
          <p v-if="loading" class="history-loading">正在读取订阅历史…</p>
          <div v-else-if="error" class="error-box" role="alert">
            {{ error }} <button type="button" @click="load">重试</button>
          </div>
          <p v-else-if="!items.length" class="history-empty">暂无订阅历史。</p>
          <div v-else class="history-list">
            <article v-for="row in rows" :key="row.item.id" class="history-item">
              <img
                v-if="row.posterURL"
                :src="row.posterURL"
                alt=""
                loading="lazy"
                decoding="async"
                class="history-poster"
              />
              <div class="history-body">
                <strong>{{ row.label }}</strong>
                <span v-if="row.item.date" class="history-sub">{{ row.item.date }}</span>
                <span v-if="row.item.description" class="history-desc">{{
                  row.item.description
                }}</span>
              </div>
              <button
                type="button"
                class="history-delete"
                :disabled="deleting === row.item.id"
                @click="remove(row.item)"
              >
                删除
              </button>
            </article>
          </div>
        </VCardText>
      </VCard>
    </VDialog>
  </VThemeProvider>
</template>

<style scoped>
.history-loading,
.history-empty {
  color: var(--lm-muted, #6b7280);
  padding: 12px 0;
}
.history-list {
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.history-item {
  display: flex;
  align-items: flex-start;
  gap: 12px;
  padding: 10px 0;
  border-bottom: 1px solid rgba(0, 0, 0, 0.08);
}
.history-poster {
  width: 48px;
  height: 72px;
  object-fit: cover;
  border-radius: 6px;
  flex: 0 0 auto;
}
.history-body {
  display: flex;
  flex-direction: column;
  gap: 4px;
  min-width: 0;
  flex: 1;
}
.history-sub,
.history-desc {
  color: var(--lm-muted, #6b7280);
  font-size: 12px;
}
.history-desc {
  white-space: pre-line;
}
.history-delete {
  flex: 0 0 auto;
  border: 0;
  background: transparent;
  color: #b91c1c;
  cursor: pointer;
}
.history-delete:disabled {
  opacity: 0.5;
  cursor: default;
}
</style>
