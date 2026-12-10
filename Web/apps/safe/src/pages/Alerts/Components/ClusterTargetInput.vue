<template>
  <div class="w-full">
    <el-radio-group :model-value="mode" @update:model-value="setMode">
      <el-radio-button value="names">By name</el-radio-button>
      <el-radio-button value="selector">By labels</el-radio-button>
    </el-radio-group>
    <el-select
      v-if="mode === 'names'"
      :model-value="model.names ?? []"
      multiple
      filterable
      placeholder="Select clusters"
      class="w-full mt-2"
      @update:model-value="(names: string[]) => (model = { names })"
    >
      <el-option
        v-for="c in clusterStore.items"
        :key="c.clusterId"
        :label="c.clusterId"
        :value="c.clusterId"
      />
    </el-select>
    <template v-else>
      <KeyValueList
        v-model="pairs"
        class="mt-2"
        add-button-text="Add label"
        info="Clusters carrying all of these labels"
      />
      <div v-if="expressions" class="text-[12px] text-[var(--el-text-color-secondary)]">
        Also requires {{ expressions }}
      </div>
    </template>
  </div>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import KeyValueList from '@/components/Base/KeyValueList.vue'
import type { ClusterTarget } from '@/services/alert/type'
import { useClusterStore } from '@/stores/cluster'
import { formatLabelSelector } from '@/utils/labelSelector'
import { fromPairs, toPairs } from '../ruleForm'

const model = defineModel<ClusterTarget>({ required: true })
const clusterStore = useClusterStore()

const mode = computed(() => (model.value.selector ? 'selector' : 'names'))

// Kept apart from the model, so a row survives while its key is still empty.
const pairs = ref(toPairs(model.value.selector?.matchLabels))

// The editor changes only matchLabels; expressions set through the interface are kept as they are.
const expressions = computed(() => {
  const matchExpressions = model.value.selector?.matchExpressions
  return matchExpressions?.length ? formatLabelSelector({ matchExpressions }) : ''
})

const setMode = (m: string | number | boolean | undefined) => {
  model.value =
    m === 'selector' ? { selector: { matchLabels: fromPairs(pairs.value) } } : { names: [] }
}

watch(
  pairs,
  (p) => {
    if (mode.value !== 'selector') return
    model.value = { selector: { ...model.value.selector, matchLabels: fromPairs(p) } }
  },
  { deep: true },
)
</script>
