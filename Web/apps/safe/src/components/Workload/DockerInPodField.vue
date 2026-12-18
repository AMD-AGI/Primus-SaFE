<template>
  <el-form-item label="Docker in Pod" data-testid="docker-in-pod-field">
    <el-switch
      :model-value="model"
      :disabled="disabled || !!refusal"
      class="mr-2"
      @update:model-value="(val: string | number | boolean) => (model = val === true)"
    />
    <el-text size="small" type="info">
      <el-icon class="mr-1"><InfoFilled /></el-icon>
      {{ refusal || DOCKER_IN_POD_HINT }}
    </el-text>
  </el-form-item>
</template>

<script lang="ts" setup>
import { computed, watch } from 'vue'
import { InfoFilled } from '@element-plus/icons-vue'
import { useUserStore } from '@/stores/user'
import { useWorkspaceStore } from '@/stores/workspace'
import { DOCKER_IN_POD_HINT, dockerInPodRefusal } from '@/utils/dockerInPod'

const props = withDefaults(
  defineProps<{
    /** Workspace the workload is created in. Defaults to the current workspace. */
    workspaceId?: string
    /** The form creates a CI/CD kind. */
    cicd?: boolean
    disabled?: boolean
  }>(),
  { workspaceId: '', cicd: false, disabled: false },
)

const model = defineModel<boolean>({ default: false })

const userStore = useUserStore()
const workspaceStore = useWorkspaceStore()

const refusal = computed(() => {
  const id = props.workspaceId || workspaceStore.currentWorkspaceId || ''
  const profile = userStore.profile
  return dockerInPodRefusal({
    external: workspaceStore.items.find((ws) => ws.workspaceId === id)?.external === true,
    cicd: props.cicd,
    privileged:
      userStore.isManager ||
      (profile?.managedWorkspaces ?? []).some((ws) => ws.id === id) ||
      (profile?.importantWorkspaces ?? []).includes(id),
  })
})

// A value the user may not submit is turned off, e.g. one carried over from a cloned workload.
watch(
  [refusal, model],
  () => {
    if (refusal.value && model.value && !props.disabled) model.value = false
  },
  { immediate: true },
)
</script>
