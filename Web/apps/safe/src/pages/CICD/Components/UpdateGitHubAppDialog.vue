<template>
  <el-dialog v-model="visible" title="Update GitHub App" width="560px" destroy-on-close>
    <el-text type="info" size="small">{{ GITHUB_APP_CLEANUP_INFO }}</el-text>
    <el-form ref="formRef" :model="form" :rules="rules" label-width="auto" class="mt-4">
      <GitHubAppFields
        v-model:app-id="form.githubAppId"
        v-model:installation-id="form.githubAppInstallationId"
        v-model:private-key="form.githubAppPrivateKey"
      />
    </el-form>
    <template #footer>
      <el-button @click="visible = false">Cancel</el-button>
      <el-button type="primary" :loading="saving" @click="onSubmit">Update</el-button>
    </template>
  </el-dialog>
</template>

<script lang="ts" setup>
import { reactive, ref, watch } from 'vue'
import { ElMessage, type FormInstance, type FormItemRule } from 'element-plus'
import { editWorkload } from '@/services'
import GitHubAppFields from './GitHubAppFields.vue'
import {
  GITHUB_APP_CLEANUP_INFO,
  buildGitHubAppPayload,
  validateGitHubApp,
  type GitHubAppForm,
} from './githubAuth'

const props = defineProps<{ workloadId: string }>()
const visible = defineModel<boolean>('visible', { required: true })

const emptyForm = (): GitHubAppForm => ({
  githubAppId: '',
  githubAppInstallationId: '',
  githubAppPrivateKey: '',
})
const form = reactive(emptyForm())
const formRef = ref<FormInstance>()
const saving = ref(false)

const fieldRule = (field: keyof GitHubAppForm): FormItemRule[] => [
  {
    required: true,
    validator: (_rule, _value, callback) => {
      const message = validateGitHubApp(form)[field]
      callback(message ? new Error(message) : undefined)
    },
    trigger: 'blur',
  },
]
const rules = {
  githubAppId: fieldRule('githubAppId'),
  githubAppInstallationId: fieldRule('githubAppInstallationId'),
  githubAppPrivateKey: fieldRule('githubAppPrivateKey'),
}

// The private key does not outlive the dialog.
watch(visible, () => Object.assign(form, emptyForm()))

const onSubmit = async () => {
  const valid = await formRef.value?.validate().catch(() => false)
  if (!valid) return
  saving.value = true
  try {
    await editWorkload(props.workloadId, { githubApp: buildGitHubAppPayload(form) })
    ElMessage.success('GitHub App updated successfully')
    visible.value = false
  } catch (error) {
    console.error('Failed to update GitHub App:', error)
  } finally {
    saving.value = false
  }
}
</script>
