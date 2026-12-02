<template>
  <span v-if="!users.length">-</span>
  <el-tooltip v-else placement="top" :show-after="200">
    <template #content>
      <div v-for="u in users" :key="u.id" class="leading-5">
        {{ nameOf(u)
        }}<span v-if="u.email && u.email !== nameOf(u)" class="opacity-70"> · {{ u.email }}</span>
      </div>
    </template>
    <div class="user-group">
      <div class="user-group__stack">
        <UserAvatar
          v-for="u in users.slice(0, max)"
          :key="u.id"
          class="user-group__avatar"
          :name="nameOf(u)"
          :avatar-url="u.avatarUrl"
          :size="24"
        />
      </div>
      <span class="user-group__label">{{ nameOf(users[0]) }}</span>
      <span v-if="users.length > 1" class="user-group__more">+{{ users.length - 1 }}</span>
    </div>
  </el-tooltip>
</template>

<script setup lang="ts">
import UserAvatar from './UserAvatar.vue'

// Several people in one cell: overlapped avatars, the first name and a count; the tooltip lists everyone.
interface GroupUser {
  id: string
  name?: string
  email?: string
  avatarUrl?: string
}

withDefaults(defineProps<{ users: GroupUser[]; max?: number }>(), { max: 3 })

const nameOf = (u: GroupUser) => u.name || u.email || u.id
</script>

<style scoped>
.user-group {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  max-width: 100%;
  cursor: default;
}
.user-group__stack {
  display: inline-flex;
  flex-shrink: 0;
}
.user-group__avatar {
  box-shadow: 0 0 0 2px var(--el-bg-color);
}
.user-group__avatar + .user-group__avatar {
  margin-left: -8px;
}
.user-group__label {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.user-group__more {
  flex-shrink: 0;
  color: var(--el-text-color-secondary);
  font-size: 12px;
}
</style>
