<template>
  <div class="suite-progress" :class="`suite-progress--${size}`">
    <div class="suite-progress__head">
      <span v-if="progress.total" class="suite-progress__count">
        <b>{{ progress.ready }}</b> / {{ progress.total }} clusters ready
      </span>
      <span v-else class="suite-progress__count">No progress reported yet</span>
      <span v-if="progress.problems.length" class="suite-progress__problems">
        <span v-for="p in progress.problems" :key="p.phase" :style="{ color: TONE_COLOR[p.tone] }">
          {{ p.count }} {{ p.phase.toLowerCase() }}
        </span>
      </span>
    </div>
    <el-tooltip placement="top" :disabled="!progress.segments.length">
      <template #content>
        <div v-for="s in progress.segments" :key="s.phase" class="flex items-center gap-2">
          <i class="suite-progress__dot" :style="{ background: TONE_COLOR[s.tone] }" />
          {{ s.phase }}: {{ s.count }}
        </div>
      </template>
      <div class="suite-progress__bar">
        <div
          v-for="s in progress.segments"
          :key="s.phase"
          class="suite-progress__seg"
          :style="{ flexGrow: s.count, background: TONE_COLOR[s.tone] }"
        />
      </div>
    </el-tooltip>
  </div>
</template>
<script lang="ts" setup>
import { computed } from 'vue'
import type { SuiteClusterPhase } from '@/services'
import { suiteProgress, TONE_COLOR } from '../suiteStatus'

const props = withDefaults(
  defineProps<{
    phases: Partial<Record<SuiteClusterPhase, number>>
    total?: number
    size?: 'small' | 'large'
  }>(),
  { size: 'small' },
)

const progress = computed(() => suiteProgress(props.phases, props.total))
</script>
<style scoped>
.suite-progress {
  display: flex;
  flex-direction: column;
  gap: 6px;
  min-width: 0;
}
.suite-progress__head {
  display: flex;
  align-items: baseline;
  gap: 12px;
  font-size: 13px;
  color: var(--el-text-color-secondary);
}
.suite-progress__count b {
  color: var(--el-text-color-primary);
  font-weight: 600;
}
.suite-progress--large .suite-progress__head {
  font-size: 14px;
}
.suite-progress--large .suite-progress__count b {
  font-size: 20px;
}
.suite-progress__problems {
  display: inline-flex;
  gap: 10px;
  font-weight: 500;
}
.suite-progress__bar {
  display: flex;
  gap: 2px;
  height: 6px;
  border-radius: 3px;
  overflow: hidden;
  background: var(--el-fill-color);
}
.suite-progress--large .suite-progress__bar {
  height: 8px;
}
.suite-progress__seg {
  flex-basis: 0;
  min-width: 4px;
}
.suite-progress__dot {
  display: inline-block;
  width: 8px;
  height: 8px;
  border-radius: 50%;
}
</style>
