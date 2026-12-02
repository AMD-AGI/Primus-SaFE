<template>
  <img
    v-if="avatarUrl && !broken"
    class="user-avatar"
    :src="avatarUrl"
    :alt="name"
    :style="{ width: size + 'px', height: size + 'px' }"
    @error="broken = true"
  />
  <LetterAvatar v-else class="user-avatar" :name="name" :size="size" />
</template>

<script setup lang="ts">
import { ref, watch } from 'vue'
import LetterAvatar from './LetterAvatar.vue'

// A person's round avatar: the picture when the account has one that loads, else the initial.
const props = withDefaults(
  defineProps<{
    name: string
    avatarUrl?: string
    size?: number
  }>(),
  { avatarUrl: '', size: 28 },
)

const broken = ref(false)
watch(
  () => props.avatarUrl,
  () => {
    broken.value = false
  },
)
</script>

<style scoped>
.user-avatar.user-avatar {
  flex-shrink: 0;
  border-radius: 50%;
  object-fit: cover;
}
</style>
