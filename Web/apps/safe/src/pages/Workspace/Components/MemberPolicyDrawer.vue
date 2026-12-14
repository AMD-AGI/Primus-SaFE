<template>
  <el-drawer
    :model-value="visible"
    :title="`${member?.userName || member?.user || ''} · ${workspaceId}`"
    size="640px"
    destroy-on-close
    @update:model-value="(v: boolean) => emit('update:visible', v)"
  >
    <template v-if="member">
      <div class="chain mb-4">
        <span class="chain-item">workspace: {{ defaultTier || 'none' }}</span>
        <span class="sep">→</span>
        <span class="chain-item">
          {{ member.teams.length ? `team ${member.teams.join(', ')}` : 'no team' }}:
          {{ member.inheritedTier || 'none' }}
        </span>
        <span class="sep">→</span>
        <span class="chain-item" :class="{ active: !!tier || hasPersonal }">
          {{ member.userName || member.user }}: {{ tier || 'inherit'
          }}{{ hasPersonal ? ' + custom' : '' }}
        </span>
      </div>

      <h4 class="section-title">Tier</h4>
      <el-radio-group v-model="tier" class="tier-group">
        <el-radio-button value="">Inherit ({{ member.inheritedTier || 'none' }})</el-radio-button>
        <el-radio-button v-for="t in tiers" :key="t.name" :value="t.name">
          <el-tooltip :content="tierSummary(t)" placement="top">
            <span>{{ t.label }}</span>
          </el-tooltip>
        </el-radio-button>
      </el-radio-group>

      <div class="flex items-center justify-between mt-5">
        <h4 class="section-title m-0">Personal values</h4>
        <el-button link type="primary" @click="resetPersonal">Follow the tier for all</el-button>
      </div>
      <div class="text-[12px] text-gray-400 mb-2">
        A custom value overrides the tier for that value only; the rest keeps following the tier.
        {{
          isAdmin
            ? 'A custom resource value set by a system admin is not counted against team totals.'
            : 'A custom resource value counts against team totals and must stay within their limits.'
        }}
      </div>
      <div class="value-grid">
        <template v-for="d in RESOURCE_DIMS" :key="d">
          <span class="label">{{ DIM_LABELS[d] }}</span>
          <el-switch
            v-model="form.resources[d].custom"
            active-text="Custom"
            inactive-text="Tier"
            inline-prompt
          />
          <el-input
            v-if="form.resources[d].custom"
            v-model="form.resources[d].value"
            :placeholder="
              d === 'memory' ? 'e.g. 512Gi, -1 for no limit' : 'e.g. 16, -1 for no limit'
            "
            style="width: 220px"
          />
          <span v-else class="follow">{{ formatCap(member.maxResources[d]) }}</span>
        </template>
        <template v-for="s in SCOPES" :key="`rt-${s}`">
          <span class="label">Max runtime · {{ s }}</span>
          <el-switch
            v-model="form.runtime[s].custom"
            active-text="Custom"
            inactive-text="Tier"
            inline-prompt
          />
          <div v-if="form.runtime[s].custom" class="flex items-center gap-2">
            <el-input-number
              v-model="form.runtime[s].hours"
              :min="1 / 60"
              :max="720"
              :disabled="form.runtime[s].unlimited"
              controls-position="right"
              style="width: 130px"
            />
            <span class="text-[12px]">hours</span>
            <el-checkbox v-model="form.runtime[s].unlimited">No limit</el-checkbox>
          </div>
          <span v-else class="follow">follows the tier</span>
        </template>
        <template v-for="s in IDLE_SCOPES" :key="`idle-${s}`">
          <span class="label">Idle timeout · {{ s }}</span>
          <el-switch
            v-model="form.idle[s].custom"
            active-text="Custom"
            inactive-text="Tier"
            inline-prompt
          />
          <el-input
            v-if="form.idle[s].custom"
            v-model="form.idle[s].value"
            placeholder="e.g. 4h, -1 for none"
            style="width: 220px"
          />
          <span v-else class="follow">follows the tier</span>
        </template>
      </div>

      <h4 class="section-title mt-5">Privileges</h4>
      <div v-if="!privilegeOptions.length" class="text-[12px] text-gray-400">No privileges.</div>
      <el-checkbox-group v-model="privileges" class="flex flex-col">
        <el-checkbox
          v-for="p in privilegeOptions"
          :key="p.name"
          :value="p.name"
          :disabled="!isAdmin && !p.grantable"
        >
          {{ p.label }}
          <span v-if="!isAdmin && !p.grantable" class="text-[12px] text-gray-400">
            (granted by system administrators)
          </span>
        </el-checkbox>
      </el-checkbox-group>

      <template v-if="member.others?.length">
        <h4 class="section-title mt-5">Other policies</h4>
        <el-tag v-for="o in member.others" :key="o" type="info" class="mr-1">{{ o }}</el-tag>
      </template>

      <h4 class="section-title mt-5">Now</h4>
      <el-descriptions :column="1" border size="small">
        <el-descriptions-item v-for="d in RESOURCE_DIMS" :key="d" :label="DIM_LABELS[d]">
          {{ formatCap(member.maxResources[d]) }}
          <span class="text-[12px] text-gray-400 ml-2">
            {{ sourceOf(d) }}
          </span>
        </el-descriptions-item>
        <el-descriptions-item
          v-for="t in member.teamTotals ?? []"
          :key="t.team"
          :label="`Team total ${t.team}`"
        >
          GPU {{ formatCap(t.gpu) }} · CPU {{ formatCap(t.cpu) }} · Memory {{ formatCap(t.memory) }}
        </el-descriptions-item>
      </el-descriptions>
      <el-alert
        v-if="stale"
        class="mt-3"
        type="warning"
        :closable="false"
        show-icon
        title="Someone else changed this member's policy. Loading the latest values; review them and save again."
      />
      <el-alert
        v-if="!quotaFromPolicies"
        class="mt-3"
        type="info"
        :closable="false"
        show-icon
        title="Resource and runtime limits are still read from Qos until the migration finishes. Saved values take effect once limits are read from policies."
      />
    </template>

    <template #footer>
      <el-button @click="emit('update:visible', false)">Cancel</el-button>
      <el-button type="primary" :loading="saving" :disabled="stale" @click="onSave">Save</el-button>
    </template>
  </el-drawer>
</template>

<script lang="ts" setup>
import { computed, ref, watch } from 'vue'
import { ElMessage } from 'element-plus'
import { putMemberPolicy, type MemberPolicy, type PolicyItem } from '@/services'
import { statusOf } from '@/utils/httpStatus'
import {
  DIM_LABELS,
  GRANTABLE_WORKSPACE_ADMIN,
  IDLE_SCOPES,
  LABEL_GRANTABLE,
  RESOURCE_DIMS,
  SCOPES,
  formatCap,
  fromPersonalForm,
  tierSummary,
  toPersonalForm,
  type ResourceDim,
  type TierOption,
} from './policyFormat'

const props = defineProps<{
  visible: boolean
  workspaceId: string
  member: MemberPolicy | null
  resourceVersion?: string
  defaultTier?: string
  quotaFromPolicies: boolean
  tiers: TierOption[]
  privilegePolicies: PolicyItem[]
  isAdmin: boolean
}>()
const emit = defineEmits<{
  (e: 'update:visible', v: boolean): void
  (e: 'saved', m: MemberPolicy): void
  (e: 'conflict', user: string): void
}>()

const tier = ref('')
const form = ref(toPersonalForm())
const privileges = ref<string[]>([])
const saving = ref(false)
// Set after a conflict until the parent passes the member read again, so the values read before
// the conflict are never saved over the other change.
const stale = ref(false)

watch(
  () => [props.visible, props.member] as const,
  ([visible, m]) => {
    if (!visible || !m) return
    stale.value = false
    tier.value = m.tier ?? ''
    form.value = toPersonalForm(m.personal)
    privileges.value = [...m.privileges]
  },
  { immediate: true },
)

const hasPersonal = computed(() => {
  try {
    return Object.keys(fromPersonalForm(form.value)).length > 0
  } catch {
    return true
  }
})

// Every privilege that can be offered, plus those the member holds that the list does not show.
const privilegeOptions = computed(() => {
  const opts = props.privilegePolicies.map((p) => ({
    name: p.name,
    label: p.privilege?.name || p.name,
    grantable: p.labels?.[LABEL_GRANTABLE] === GRANTABLE_WORKSPACE_ADMIN,
  }))
  for (const name of props.member?.privileges ?? []) {
    if (!opts.some((o) => o.name === name)) opts.push({ name, label: name, grantable: false })
  }
  return opts
})

const sourceOf = (d: ResourceDim) => {
  const m = props.member
  if (!m) return ''
  if (m.maxResources.source === 'qos') return 'from Qos'
  const policy = m.maxResources[`${d}Policy` as const]
  if (!policy) return ''
  return m.personal?.maxResources?.[d] ? `custom (${policy})` : policy
}

const resetPersonal = () => {
  form.value = toPersonalForm()
}

const onSave = async () => {
  if (!props.member || stale.value) return
  let personal
  try {
    personal = fromPersonalForm(form.value)
  } catch (err) {
    ElMessage.error((err as Error).message)
    return
  }
  saving.value = true
  try {
    const saved = await putMemberPolicy(props.workspaceId, props.member.user, {
      tier: tier.value,
      personal,
      privileges: privileges.value,
      resourceVersion: props.resourceVersion,
    })
    ElMessage.success('Saved.')
    emit('saved', saved)
    emit('update:visible', false)
  } catch (err) {
    if (statusOf(err) === 409) {
      stale.value = true
      emit('conflict', props.member.user)
    }
    console.error(err)
  } finally {
    saving.value = false
  }
}
</script>

<style scoped>
.section-title {
  margin: 0 0 8px;
  font-size: 14px;
  font-weight: 600;
}
.chain {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
  font-size: 12px;
}
.chain-item {
  padding: 2px 8px;
  border-radius: 6px;
  border: 1px solid var(--el-border-color);
}
.chain-item.active {
  border-color: var(--el-color-primary);
  color: var(--el-color-primary);
}
.sep {
  color: var(--el-text-color-secondary);
}
.tier-group {
  flex-wrap: wrap;
}
.value-grid {
  display: grid;
  grid-template-columns: 160px 80px 1fr;
  align-items: center;
  row-gap: 8px;
  column-gap: 12px;
  font-size: 13px;
}
.value-grid .label {
  color: var(--el-text-color-regular);
}
.follow {
  color: var(--el-text-color-secondary);
}
</style>
