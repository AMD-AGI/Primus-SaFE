<template>
  <el-text class="block textx-18 font-500" tag="b">Policy</el-text>
  <el-tabs v-model="tab" class="mt-4">
    <el-tab-pane label="Tiers" name="tiers">
      <el-card class="mt-2 safe-card" shadow="never">
        <TiersPanel />
      </el-card>
    </el-tab-pane>
    <el-tab-pane v-if="userStore.hasManagerAccess" label="Changes" name="changes" lazy>
      <el-card class="mt-2 safe-card" shadow="never">
        <PolicyChanges />
      </el-card>
    </el-tab-pane>
  </el-tabs>
</template>

<script lang="ts" setup>
import { ref } from 'vue'
import { useUserStore } from '@/stores/user'
import TiersPanel from '@/pages/Workspace/Components/TiersPanel.vue'
import PolicyChanges from '@/pages/Workspace/Components/PolicyChanges.vue'

const userStore = useUserStore()
const tab = ref('tiers')

defineOptions({
  name: 'PolicyPage',
})
</script>
