<template>
  <el-form-item label="App ID" prop="githubAppId">
    <el-input v-model="appId" placeholder="Enter GitHub App ID" />
  </el-form-item>
  <el-form-item label="Installation ID" prop="githubAppInstallationId">
    <el-input v-model="installationId" placeholder="Enter GitHub App installation ID" />
  </el-form-item>
  <el-form-item ref="privateKeyItem" label="Private Key" prop="githubAppPrivateKey">
    <div class="w-full">
      <el-input
        v-model="privateKey"
        :rows="5"
        type="textarea"
        placeholder="Paste the GitHub App private key PEM"
        show-word-limit
      />
      <div class="pem-file-row">
        <el-button @click="fileInput?.click()">Choose PEM file</el-button>
        <span class="pem-file-name">{{ fileName || 'No file selected' }}</span>
        <input
          ref="fileInput"
          class="pem-file-input"
          type="file"
          accept=".pem,.key,text/plain"
          @change="onFileChange"
        />
      </div>
    </div>
  </el-form-item>
</template>

<script lang="ts" setup>
import { nextTick, ref, watch } from 'vue'
import type { FormItemInstance } from 'element-plus'

const appId = defineModel<string>('appId', { required: true })
const installationId = defineModel<string>('installationId', { required: true })
const privateKey = defineModel<string>('privateKey', { required: true })

const privateKeyItem = ref<FormItemInstance>()
const fileInput = ref<HTMLInputElement>()
const fileName = ref('')
watch(privateKey, (value) => {
  if (!value) fileName.value = ''
})

const onFileChange = async (event: Event) => {
  const input = event.target as HTMLInputElement
  const file = input.files?.[0]
  if (!file) return
  fileName.value = file.name
  privateKey.value = await file.text()
  input.value = ''
  await nextTick()
  privateKeyItem.value?.validate('').catch(() => undefined)
}
</script>

<style scoped>
.pem-file-row {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-top: 8px;
}
.pem-file-name {
  font-size: 12px;
  color: var(--el-text-color-secondary);
}
.pem-file-input {
  display: none;
}
</style>
