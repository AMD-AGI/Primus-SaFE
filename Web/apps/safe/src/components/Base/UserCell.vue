<template>
  <div class="user-cell">
    <UserAvatar :name="label" :avatar-url="avatarUrl" :size="28" />
    <div class="min-w-0">
      <div class="user-cell__name" :title="label">{{ label }}</div>
      <div v-if="email && email !== label" class="user-cell__sub" :title="email">{{ email }}</div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import UserAvatar from './UserAvatar.vue'

// The one way a table cell or a detail row shows a person: avatar, name, and the e-mail below it.
const props = withDefaults(
  defineProps<{
    name?: string
    email?: string
    // Shown when the person has no name
    id?: string
    avatarUrl?: string
  }>(),
  { name: '', email: '', id: '', avatarUrl: '' },
)

const label = computed(() => props.name || props.email || props.id || '-')
</script>

<style scoped>
.user-cell {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
}
.user-cell__name {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  color: var(--el-text-color-primary);
  line-height: 18px;
}
.user-cell__sub {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  color: var(--el-text-color-secondary);
  font-size: 12px;
  line-height: 16px;
}
</style>
