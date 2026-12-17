<template>
  <el-alert
    v-if="noWorkspace"
    type="info"
    :closable="false"
    show-icon
    title="You have no workspace yet"
  >
    <div>Request access to a workspace, or join a team that has one.</div>
    <div class="flex flex-wrap gap-2 mt-2">
      <el-button type="primary" size="small" @click="router.push('/workspace-access')">
        Request workspace access
      </el-button>
      <el-button v-if="teamsLink" size="small" @click="openTeams">View teams</el-button>
    </div>
  </el-alert>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useRouter } from 'vue-router'
import { useUserStore } from '@/stores/user'
import { useWorkspaceStore } from '@/stores/workspace'
import { openIdentityConsole, teamsUrl } from '@/utils/identityConsole'

const router = useRouter()
const userStore = useUserStore()
const store = useWorkspaceStore()

// A user who is not a system administrator and has no workspace is pointed to the access request page.
const noWorkspace = computed(
  () => store.isFetched && !store.items.length && !userStore.hasManagerAccess,
)
// The team list of the identity console, empty when no console address is set.
const teamsLink = computed(() => teamsUrl(userStore.envs?.identityConsoleUrl))
// Opens the team list of the identity console, signing in there first when needed.
const openTeams = () => openIdentityConsole(userStore.envs, teamsLink.value)
</script>
