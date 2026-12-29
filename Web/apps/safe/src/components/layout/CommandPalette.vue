<template>
  <el-dialog
    v-model="open"
    class="command-palette"
    width="640px"
    top="12vh"
    :show-close="false"
    append-to-body
    @open-auto-focus="focusField"
    @closed="query = ''"
  >
    <div class="palette-head">
      <el-icon :size="18" class="palette-head__icon"><Search /></el-icon>
      <input
        ref="inputRef"
        v-model="query"
        class="palette-input"
        placeholder="Search pages, workloads and nodes"
        @keydown="onKey"
      />
      <kbd class="palette-key">Esc</kbd>
    </div>

    <div ref="bodyRef" class="palette-body">
      <template v-for="group in groups" :key="group.title">
        <div class="palette-group">{{ group.title }}</div>
        <button
          v-for="hit in group.hits"
          :key="hit.key"
          type="button"
          class="palette-hit"
          :class="{ 'is-active': hit.key === activeKey }"
          @mousemove="activeKey = hit.key"
          @click="go(hit)"
        >
          <el-icon class="palette-hit__icon"><component :is="group.icon" /></el-icon>
          <span class="palette-hit__name">{{ hit.name }}</span>
          <span class="palette-hit__detail">{{ hit.detail }}</span>
        </button>
      </template>
      <div v-if="query.trim() && !hits.length" class="palette-empty">
        <el-icon :size="28"><Search /></el-icon>
        <span>{{ searching ? 'Searching…' : `No matches for “${query.trim()}”` }}</span>
      </div>
    </div>

    <div class="palette-foot">
      <span><kbd class="palette-key">↑</kbd><kbd class="palette-key">↓</kbd> Move</span>
      <span><kbd class="palette-key">↵</kbd> Open</span>
      <span><kbd class="palette-key">Esc</kbd> Close</span>
    </div>
  </el-dialog>
</template>

<script setup lang="ts">
import { computed, nextTick, ref, watch, type Component } from 'vue'
import { useRouter } from 'vue-router'
import { useDebounceFn } from '@vueuse/core'
import { Cpu, Document, Monitor, Search } from '@element-plus/icons-vue'
import { matchPages, searchRemote, type SearchHit, type SearchResults } from './globalSearch'

const props = defineProps<{
  pages: SearchHit[]
  // Offered before anything is typed: the pages of the menu in view.
  suggestions: SearchHit[]
  // Where workloads and nodes are looked for; see searchRemote.
  scope: { workspaceId?: string; allNodes: boolean }
}>()
const open = defineModel<boolean>({ default: false })

const router = useRouter()
const inputRef = ref<HTMLInputElement>()
const bodyRef = ref<HTMLElement>()
const query = ref('')
const remote = ref<SearchResults>({ workloads: [], nodes: [] })
const searching = ref(false)
const activeKey = ref('')

interface HitGroup {
  title: string
  icon: Component
  hits: SearchHit[]
}

const groups = computed<HitGroup[]>(() => {
  if (!query.value.trim()) return [{ title: 'Jump to', icon: Document, hits: props.suggestions }]
  return [
    { title: 'Pages', icon: Document, hits: matchPages(props.pages, query.value) },
    { title: 'Workloads', icon: Cpu, hits: remote.value.workloads },
    { title: 'Nodes', icon: Monitor, hits: remote.value.nodes },
  ].filter((group) => group.hits.length)
})
const hits = computed(() => groups.value.flatMap((group) => group.hits))

// Each change of the query takes a number, and only the latest is looked up and shown: a lookup of
// an earlier text, still waiting for its delay or for its answer, is dropped.
let seq = 0
const lookUp = useDebounceFn(async (q: string, mine: number) => {
  if (mine !== seq) return
  const found = await searchRemote(q, props.scope)
  if (mine !== seq) return
  remote.value = found
  searching.value = false
}, 250)

// The dialog's focus trap moves the focus to its container in a microtask after this event, and the
// event cannot be cancelled, so the field takes the focus in the next task.
const focusField = () => setTimeout(() => inputRef.value?.focus())

watch(query, (q) => {
  const mine = ++seq
  const term = q.trim()
  remote.value = { workloads: [], nodes: [] }
  searching.value = term.length >= 2
  if (searching.value) lookUp(term, mine)
})
// The first row is selected from the start, so Enter opens it before any arrow key.
watch(
  hits,
  (list) => {
    if (!list.some((hit) => hit.key === activeKey.value)) activeKey.value = list[0]?.key ?? ''
  },
  { immediate: true },
)

const go = (hit: SearchHit) => {
  open.value = false
  router.push(hit.path)
}

const onKey = (event: KeyboardEvent) => {
  // The Enter that confirms the text of an input method (Chinese, Japanese) is not a choice.
  if (event.isComposing) return
  const list = hits.value
  const at = list.findIndex((hit) => hit.key === activeKey.value)
  if (event.key === 'Enter' && at >= 0) {
    go(list[at])
  } else if (event.key === 'ArrowDown' || event.key === 'ArrowUp') {
    event.preventDefault()
    const step = event.key === 'ArrowDown' ? 1 : -1
    activeKey.value = list[(at + step + list.length) % list.length]?.key ?? ''
    nextTick(() => bodyRef.value?.querySelector('.is-active')?.scrollIntoView({ block: 'nearest' }))
  }
}
</script>

<style>
.command-palette.el-dialog {
  padding: 0;
  overflow: hidden;
  border-radius: 12px;
}
.command-palette .el-dialog__header {
  display: none;
}
.command-palette .el-dialog__body {
  padding: 0;
}
</style>
<style scoped>
.palette-head {
  display: flex;
  align-items: center;
  gap: 12px;
  height: 56px;
  padding: 0 16px;
  border-bottom: 1px solid var(--el-border-color-lighter);
}
.palette-head__icon {
  color: var(--el-text-color-secondary);
}
.palette-input {
  flex: 1;
  min-width: 0;
  border: none;
  outline: none;
  background: transparent;
  color: var(--el-text-color-primary);
  font-size: 16px;
}
.palette-input::placeholder {
  color: var(--el-text-color-placeholder);
}
.palette-body {
  height: 360px;
  padding: 8px;
  overflow-y: auto;
}
.palette-group {
  padding: 10px 10px 6px;
  color: var(--el-text-color-secondary);
  font-size: 11px;
  font-weight: 600;
  letter-spacing: 0.06em;
  text-transform: uppercase;
}
.palette-hit {
  display: flex;
  align-items: center;
  gap: 10px;
  width: 100%;
  height: 40px;
  padding: 0 10px;
  border: none;
  border-radius: 8px;
  background: transparent;
  color: var(--el-text-color-primary);
  font-size: 14px;
  text-align: left;
  cursor: pointer;
}
.palette-hit.is-active {
  background: color-mix(in srgb, var(--safe-primary) 12%, transparent);
  color: var(--safe-primary);
}
.palette-hit__icon {
  flex-shrink: 0;
  color: var(--el-text-color-secondary);
}
.palette-hit.is-active .palette-hit__icon {
  color: inherit;
}
.palette-hit__name {
  flex: 1;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.palette-hit__detail {
  flex-shrink: 0;
  color: var(--el-text-color-secondary);
  font-size: 12px;
}
.palette-empty {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 12px;
  height: 100%;
  color: var(--el-text-color-secondary);
  font-size: 13px;
}
.palette-foot {
  display: flex;
  align-items: center;
  gap: 16px;
  height: 40px;
  padding: 0 16px;
  border-top: 1px solid var(--el-border-color-lighter);
  color: var(--el-text-color-secondary);
  font-size: 12px;
}
.palette-key {
  display: inline-block;
  min-width: 20px;
  margin-right: 4px;
  padding: 0 5px;
  border: 1px solid var(--el-border-color);
  border-radius: 4px;
  font-family: inherit;
  font-size: 11px;
  line-height: 18px;
  text-align: center;
}
</style>
