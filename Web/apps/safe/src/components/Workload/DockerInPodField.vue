<template>
  <el-form-item label="Docker in Pod" data-testid="docker-in-pod-field">
    <el-switch
      :model-value="model"
      :disabled="disabled || (!!refusal && !(keep && model))"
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
import { ElMessage } from 'element-plus'
import { InfoFilled } from '@element-plus/icons-vue'
import { useUserStore } from '@/stores/user'
import { useWorkspaceStore } from '@/stores/workspace'
import { DOCKER_IN_POD_HINT, dockerInPodRefusal, dockerInPodTurnedOff } from '@/utils/dockerInPod'

const props = withDefaults(
  defineProps<{
    /** Workspace the workload is created in. Defaults to the current workspace. */
    workspaceId?: string
    /** The form creates a CI/CD kind. */
    cicd?: boolean
    /** The form resumes a workload: a value that is on stays on until the user turns it off. */
    keep?: boolean
    disabled?: boolean
  }>(),
  { workspaceId: '', cicd: false, keep: false, disabled: false },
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

/** Whether the current value is one the user may not submit and the form does not keep. */
const rejected = () => !!refusal.value && model.value && !props.disabled && !props.keep

// The value the field is mounted with is the one the form had before it was filled; it is turned
// off without a warning.
if (rejected()) model.value = false

// A value that arrives later, e.g. one carried over from a cloned workload, is turned off with a
// warning. A kept value is left as it is.
watch([refusal, model, () => props.keep], () => {
  if (!rejected()) return
  model.value = false
  ElMessage.warning(dockerInPodTurnedOff(refusal.value))
})
</script>
