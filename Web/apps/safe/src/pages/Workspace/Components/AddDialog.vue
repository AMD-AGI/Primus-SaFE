<template>
  <el-drawer
    :model-value="visible"
    :title="`${props.action} Workspace`"
    :close-on-click-modal="false"
    size="820px"
    direction="rtl"
    destroy-on-close
    append-to-body
    class="training-drawer"
    @close="emit('update:visible', false)"
    @open="onOpen"
  >
    <div class="drawer-body">
      <el-form
        ref="ruleFormRef"
        :model="form"
        label-width="120px"
        :rules="rules"
        :validate-on-rule-change="false"
      >
        <!-- ===== Basic Information ===== -->
        <div class="section-card">
          <div class="section-header">
            <div class="section-bar"></div>
            <div>
              <div class="section-title">Basic Information</div>
              <div class="section-subtitle">Name, description, and cluster assignment</div>
            </div>
          </div>

          <el-row :gutter="16">
            <el-col :span="12">
              <el-form-item label="Name" prop="name">
                <el-input v-model="form.name" :disabled="isEdit" />
              </el-form-item>
            </el-col>
            <el-col :span="12">
              <el-form-item label="Cluster" prop="clusterId">
                <el-select v-model="form.clusterId" placeholder="please select cluster">
                  <el-option
                    v-for="item in store.items"
                    :key="item.clusterId"
                    :label="item.clusterId"
                    :value="item.clusterId"
                  />
                </el-select>
              </el-form-item>
            </el-col>
          </el-row>

          <el-form-item label="Description">
            <el-input v-model="form.description" :rows="2" type="textarea" />
          </el-form-item>

          <el-row :gutter="16">
            <el-col :span="12">
              <el-form-item label="Node Flavor" prop="flavorId">
                <el-select v-model="form.flavorId" placeholder="please select flavor name">
                  <el-option v-for="item in state.flavorOptions" :key="item" :label="item" :value="item" />
                </el-select>
              </el-form-item>
            </el-col>
            <el-col :span="12">
              <el-form-item label="Image Secret">
                <el-select
                  v-model="form.imageSecretIds"
                  multiple
                  clearable
                  placeholder="please select image secret(s)"
                >
                  <el-option
                    v-for="item in state.imageSecretOptions"
                    :key="item"
                    :label="item"
                    :value="item"
                  />
                </el-select>
              </el-form-item>
            </el-col>
          </el-row>

          <el-form-item label="Teams" v-if="!isEdit">
            <el-select
              v-model="form.teams"
              multiple
              filterable
              :allow-create="!teamOptions.length"
              :loading="teamsLoading"
              placeholder="Teams whose members get access (optional)"
            >
              <el-option
                v-for="t in teamOptions"
                :key="t.id"
                :label="t.displayName || t.id"
                :value="t.id"
              >
                <span>{{ t.displayName || t.id }}</span>
                <span class="ml-2 text-[13px] text-gray-400">{{ t.id }} · {{ t.memberCount }} members</span>
              </el-option>
            </el-select>
          </el-form-item>

          <el-form-item label="Managers" v-if="isEdit">
            <el-select v-model="form.managers" filterable placeholder="please select managers" multiple>
              <el-option
                v-for="item in state.userOptions"
                :key="item.id"
                :label="item.name"
                :value="item.id"
              />
            </el-select>
          </el-form-item>
        </div>

        <!-- ===== Scheduling & Policy ===== -->
        <div class="section-card">
          <div class="section-header">
            <div class="section-bar"></div>
            <div>
              <div class="section-title">Scheduling & Policy</div>
              <div class="section-subtitle">Scopes, resource limits, and access policy</div>
            </div>
          </div>

          <el-form-item label="Scopes" prop="scopes">
            <el-checkbox-group v-model="form.scopes">
              <el-checkbox v-for="item in SCOPES_KEYS" :key="item" :label="item" :value="item" />
            </el-checkbox-group>
          </el-form-item>

          <el-form-item label="Idle Time" v-if="selectedScopes.length">
            <div class="limit-entries">
              <div v-for="scope in idleTimeConfiguredScopes" :key="scope" class="limit-row">
                <el-tag closable effect="plain" @close="removeIdleTimeScope(scope)">{{ scope }}</el-tag>
                <el-input-number
                  v-model="form.idleTime[scope]"
                  :min="0"
                  :step="5"
                  :precision="0"
                  controls-position="right"
                  placeholder="minutes"
                  size="small"
                  class="limit-input"
                />
                <span class="limit-unit">min</span>
              </div>
              <el-dropdown v-if="idleTimeAvailableScopes.length" trigger="click" @command="addIdleTimeScope">
                <el-button size="small" text type="primary">+ Add</el-button>
                <template #dropdown>
                  <el-dropdown-menu>
                    <el-dropdown-item v-for="s in idleTimeAvailableScopes" :key="s" :command="s">{{ s }}</el-dropdown-item>
                  </el-dropdown-menu>
                </template>
              </el-dropdown>
            </div>
          </el-form-item>

          <el-form-item label="Low GPU Util" v-if="selectedScopes.length">
            <div class="limit-entries">
              <div v-for="scope in lowUtilConfiguredScopes" :key="scope" class="low-util-entry">
                <div class="limit-row low-util-row">
                  <el-tag closable effect="plain" @close="removeLowUtilScope(scope)">{{ scope }}</el-tag>
                  <el-select v-model="form.lowUtilization[scope].mode" size="small" class="limit-input">
                    <el-option label="Average" value="Average" />
                    <el-option label="Min" value="Min" />
                  </el-select>
                  <span class="limit-unit">grace</span>
                  <el-input-number
                    v-model="form.lowUtilization[scope].gracePeriod"
                    :min="0"
                    :step="5"
                    :precision="0"
                    controls-position="right"
                    size="small"
                    class="limit-input"
                  />
                  <span class="limit-unit">min, notify</span>
                  <el-input-number
                    v-model="form.lowUtilization[scope].notifyBefore"
                    :min="0"
                    :step="5"
                    :precision="0"
                    controls-position="right"
                    size="small"
                    class="limit-input"
                  />
                  <span class="limit-unit">min before stop, cooldown</span>
                  <el-input-number
                    v-model="form.lowUtilization[scope].cooldown"
                    :min="0"
                    :step="5"
                    :precision="0"
                    controls-position="right"
                    size="small"
                    class="limit-input"
                    placeholder="default"
                  />
                  <span class="limit-unit">min</span>
                  <el-checkbox v-model="form.lowUtilization[scope].dryRun" size="small">Dry run</el-checkbox>
                </div>
                <div
                  v-for="(rule, i) in form.lowUtilization[scope].rules"
                  :key="i"
                  class="limit-row low-util-rule"
                >
                  <span class="limit-unit">below</span>
                  <el-input-number
                    v-model="rule.threshold"
                    :min="0"
                    :max="100"
                    :precision="0"
                    controls-position="right"
                    size="small"
                    class="limit-input"
                  />
                  <span class="limit-unit">% for</span>
                  <el-input-number
                    v-model="rule.window"
                    :min="5"
                    :max="1440"
                    :step="5"
                    :precision="0"
                    controls-position="right"
                    size="small"
                    class="limit-input"
                  />
                  <span class="limit-unit">min</span>
                  <el-button
                    v-if="form.lowUtilization[scope].rules.length > 1"
                    type="danger"
                    link
                    @click="removeLowUtilRule(scope, i)"
                  >
                    Remove
                  </el-button>
                </div>
                <el-button
                  v-if="form.lowUtilization[scope].rules.length < LOW_UTIL_MAX_RULES"
                  size="small"
                  text
                  type="primary"
                  class="low-util-rule"
                  @click="addLowUtilRule(scope)"
                >
                  + Rule
                </el-button>
              </div>
              <el-dropdown v-if="lowUtilAvailableScopes.length" trigger="click" @command="addLowUtilScope">
                <el-button size="small" text type="primary">+ Add</el-button>
                <template #dropdown>
                  <el-dropdown-menu>
                    <el-dropdown-item v-for="s in lowUtilAvailableScopes" :key="s" :command="s">{{ s }}</el-dropdown-item>
                  </el-dropdown-menu>
                </template>
              </el-dropdown>
            </div>
          </el-form-item>

          <el-row :gutter="16">
            <el-col :span="12">
              <el-form-item label="Replica" prop="replica">
                <el-input
                  v-model.number="form.replica"
                  :disabled="form.external"
                  :placeholder="form.external ? '0 (external budget)' : ''"
                />
              </el-form-item>
            </el-col>
            <el-col :span="12">
              <el-form-item label="Queue Policy" prop="queuePolicy">
                <el-select v-model="form.queuePolicy" placeholder="please select queue policy">
                  <el-option label="fifo" value="fifo" />
                  <el-option label="balance" value="balance" />
                </el-select>
              </el-form-item>
            </el-col>
          </el-row>

          <el-row :gutter="16">
            <el-col :span="12">
              <el-form-item label="Preemption" label-width="150px">
                <el-switch v-model="form.enablePreempt" :disabled="form.external" />
              </el-form-item>
            </el-col>
            <el-col :span="12">
              <el-form-item label="Default Accessible" label-width="150px">
                <el-switch v-model="form.isDefault" />
              </el-form-item>
            </el-col>
          </el-row>

          <el-row :gutter="16">
            <el-col :span="12">
              <el-form-item label="External" label-width="150px">
                <el-switch
                  v-model="form.external"
                  :disabled="isEdit"
                  @change="onExternalChange"
                />
              </el-form-item>
            </el-col>
            <el-col v-if="selectedScopes.includes('CICD')" :span="12">
              <el-form-item label-width="150px">
                <template #label>
                  <span>CICD Docker</span>
                  <el-tooltip
                    content="Run a privileged Docker daemon sidecar in hosted GitHub runner pods of this workspace. Applies to runners created after the change. Only system administrators can change it."
                    placement="top"
                  >
                    <el-icon class="ml-1"><InfoFilled /></el-icon>
                  </el-tooltip>
                </template>
                <el-select v-if="!isEdit" v-model="cicdDockerMode" :disabled="!canSetCicdDocker" style="width: 100%">
                  <el-option label="Cluster default" value="default" />
                  <el-option label="Enabled" value="on" />
                  <el-option label="Disabled" value="off" />
                </el-select>
                <el-switch v-else v-model="form.cicdDockerEnabled" :disabled="!canSetCicdDocker" />
              </el-form-item>
            </el-col>
          </el-row>
        </div>

        <!-- ===== Volumes ===== -->
        <div class="section-card">
          <div class="section-header">
            <div class="section-bar"></div>
            <div class="flex-1 flex items-center justify-between">
              <div>
                <div class="section-title">Volumes</div>
                <div class="section-subtitle">Persistent storage configuration</div>
              </div>
              <el-space wrap>
                <el-button size="small" @click="addVolume('pfs')">+ PFS</el-button>
                <el-button size="small" @click="addVolume('hostpath')">+ HostPath</el-button>
              </el-space>
            </div>
          </div>

          <el-card v-for="(v, i) in form.volumes" :key="v.uid" class="volume-card mb-3">
            <template #header>
              <div class="flex items-center justify-between">
                <div>
                  <b>{{ v.type?.toUpperCase() }}</b>
                  <span class="text-gray-500 ml-2">#{{ i + 1 }}</span>
                </div>
                <el-button type="danger" link @click="removeVolume(i)">Remove</el-button>
              </div>
            </template>

            <el-form-item
              :prop="`volumes.${i}.mountPath`"
              :rules="[{ required: true, message: 'mountPath is required', trigger: 'blur' }]"
              label="Mount Path"
            >
              <el-input v-model="v.mountPath" :disabled="v.disabled" />
            </el-form-item>

            <template v-if="v.type === 'hostpath'">
              <el-form-item
                :prop="`volumes.${i}.hostPath`"
                :rules="[{ required: true, message: 'hostPath is required', trigger: 'blur' }]"
                label="Host Path"
              >
                <el-input v-model="v.hostPath" :disabled="v.disabled" />
              </el-form-item>
            </template>

            <template v-else>
              <el-form-item
                :prop="`volumes.${i}.capacity`"
                :rules="[{ required: true, message: 'capacity is required', trigger: 'blur' }]"
                label="Capacity"
              >
                <el-input v-model="v.capacity" :disabled="v.disabled">
                  <template #append>
                    <el-select v-model="v.capacityAppend" placeholder="Select" style="width: 85px">
                      <el-option v-for="u in CAP_UNITS" :key="u" :label="u" :value="u" />
                    </el-select>
                  </template>
                </el-input>
              </el-form-item>

              <el-form-item
                :prop="`volumes.${i}.provisioningStrategy`"
                label="Strategy"
              >
                <el-segmented
                  class="form-seg"
                  v-model="v.provisioningStrategy"
                  :options="['storageClass', 'PV Selector']"
                  :disabled="v.disabled"
                />
              </el-form-item>

              <el-form-item
                v-if="v.provisioningStrategy === 'storageClass'"
                :prop="`volumes.${i}.storageClass`"
                :rules="[{ required: true, message: 'storageClass is required', trigger: 'blur' }]"
                label="Storage Class"
              >
                <el-input v-model="v.storageClass" :disabled="v.disabled" />
              </el-form-item>

              <el-form-item
                v-else
                :prop="`volumes.${i}.selectorKV`"
                :rules="[{ required: true, message: 'selector is required', trigger: 'blur' }]"
                label="PV Selector"
              >
                <div class="flex gap-2 w-full items-center" v-if="v.selectorKV">
                  <el-input
                    v-model="v.selectorKV.key"
                    placeholder="Label Key"
                    :disabled="v.disabled"
                  />
                  <el-input
                    v-model="v.selectorKV.value"
                    placeholder="Label Value"
                    :disabled="v.disabled"
                  />
                  <el-tooltip
                    content="selector is a label query over volumes to consider for binding."
                    placement="top"
                  >
                    <el-icon><InfoFilled /></el-icon>
                  </el-tooltip>
                </div>
              </el-form-item>

              <el-form-item label="Sub Path" :prop="`volumes.${i}.subPath`">
                <el-input v-model="v.subPath" :disabled="v.disabled" />
              </el-form-item>
            </template>

            <el-row :gutter="16">
              <el-col :span="16">
                <el-form-item label="Access Mode" :prop="`volumes.${i}.accessMode`">
                  <el-select v-model="v.accessMode" style="width: 220px" :disabled="v.disabled">
                    <el-option label="ReadWriteOnce" value="ReadWriteOnce" />
                    <el-option label="ReadOnlyMany" value="ReadOnlyMany" />
                    <el-option label="ReadWriteMany" value="ReadWriteMany" />
                    <el-option label="ReadWriteOncePod" value="ReadWriteOncePod" />
                  </el-select>
                </el-form-item>
              </el-col>
              <el-col :span="8">
                <el-form-item label="User Dir" :prop="`volumes.${i}.enableUserDir`">
                  <el-switch v-model="v.enableUserDir" :disabled="v.disabled" />
                </el-form-item>
              </el-col>
            </el-row>
          </el-card>

          <el-empty v-if="!form.volumes.length" description="No volumes added" :image-size="48" />
        </div>
      </el-form>
    </div>

    <template #footer>
      <div class="drawer-footer">
        <el-button @click="emit('update:visible', false)">Cancel</el-button>
        <el-button type="primary" @click="onSubmit(ruleFormRef)">Confirm</el-button>
      </div>
    </template>
  </el-drawer>
</template>

<script lang="ts" setup>
import { defineProps, defineEmits, reactive, onMounted, ref, computed, nextTick, watch } from 'vue'
import { getNodeFlavors, getSecrets } from '@/services'
import type { FlavorOptionsType } from '@/services'
import type {
  Volume,
  VolumeType,
  QueuePolicy,
  UserSelfData,
  CapUnit,
  PersistentVolumeResponse,
  PvPrefill,
  SelectorKV,
  UserT,
  VolumeWithStrategy,
  PfsVolumeWithStrategy,
  LowUtilizationPolicy,
} from '@/services'
import {
  LOW_UTIL_MAX_RULES,
  type LowUtilizationFormEntry,
  buildLowUtilization,
  goDurationToMinutes,
  minutesToGoDuration,
  newLowUtilizationEntry,
  parseLowUtilization,
} from './lowUtilizationForm'
import {
  addWorkspace,
  editWorkspace,
  getPersistentVolumes,
  getWorkspaceDetail,
  SCOPES_KEYS,
} from '@/services'
import { getUserDataList } from '@/services/login'
import { type FormInstance, type FormRules, ElMessage, ElMessageBox } from 'element-plus'
import { useUserStore } from '@/stores/user'
import { InfoFilled } from '@element-plus/icons-vue'
import { useClusterStore } from '@/stores/cluster'
import { useTeams } from '@/composables/useTeams'

const props = defineProps<{
  visible: boolean
  action: string
  wsid: string
}>()
const emit = defineEmits(['update:visible', 'success'])
const isEdit = computed(() => props.action === 'Edit')

const store = useClusterStore()
const { teams: teamOptions, loading: teamsLoading, loadTeams } = useTeams()

const state = reactive({
  flavorOptions: [] as string[],
  imageSecretOptions: [] as string[],
  userOptions: [] as UserT[],
  pvPrefill: null as PvPrefill | null,
})
const initialForm = reactive({
  name: '',
  description: '',
  clusterId: '',
  imageSecretIds: [],
  flavorId: '',
  replica: undefined as number | undefined,
  queuePolicy: 'fifo' as QueuePolicy,
  enablePreempt: false,
  cicdDockerEnabled: false,
  external: false,
  isDefault: false,
  managers: [],
  teams: [] as string[],
  volumes: [] as Volume[],
  scopes: ['Train', 'Infer', 'Authoring'],
  idleTime: {} as Record<string, number | undefined>,
  lowUtilization: {} as Record<string, LowUtilizationFormEntry>,
})

const form = reactive({ ...initialForm })

const onExternalChange = (on: boolean) => {
  if (!on) return
  form.replica = 0
  form.enablePreempt = false
}

const ruleFormRef = ref<FormInstance>()
const rules = reactive<FormRules>({
  flavorId: [{ required: true, message: 'Please select flavor name', trigger: 'change' }],
  scopes: [{ required: true, message: 'Please select scope', trigger: 'change' }],
  clusterId: [{ required: true, message: 'Please select cluster', trigger: 'change' }],
  name: [{ required: true, message: 'Please input workspace name', trigger: 'change' }],
})

const newVolume = (t: VolumeType): Volume => {
  if (t === 'hostpath') {
    return {
      uid: Date.now().toString(),
      type: 'hostpath',
      mountPath: '',
      hostPath: '',
      accessMode: 'ReadWriteMany',
      enableUserDir: false,
    }
  }
  return {
    uid: Date.now().toString(),
    type: t,
    mountPath: '',
    subPath: '',
    capacity: '',
    capacityAppend: 'Pi',
    storageClass: '',
    accessMode: 'ReadWriteMany',
    enableUserDir: false,
    provisioningStrategy: 'storageClass',
    selectorKV: { key: '', value: '' },
  }
}

const addVolume = (t: VolumeType) => {
  const volume = newVolume(t)
  form.volumes.push(volume)
}

const removeVolume = (i: number) => {
  form.volumes.splice(i, 1)
}

const toOneRecord = (kv?: SelectorKV): Record<string, string> | undefined => {
  const k = kv?.key?.trim()
  const v = kv?.value?.trim()
  if (!k || !v) return undefined
  return { [k]: v }
}
const toOneKV = (rec?: Record<string, string>) => {
  const [k, v] = Object.entries(rec ?? {})[0] ?? []
  return k && v ? { key: k, value: v } : undefined
}

const onSubmit = async (formEl: FormInstance | undefined) => {
  if (!formEl) return
  try {
    await formEl.validate()

    const volumesPayload = form.volumes?.map(({ uid, ...rest }) => {
      const clone = { ...rest }

      if (clone.type !== 'hostpath' && clone.capacity) {
        clone.capacity = `${clone.capacity}${clone.capacityAppend ?? 'Pi'}`
      }

      // Format selectorKV and handle extra fields
      if (clone.type !== 'hostpath' && clone.provisioningStrategy === 'PV Selector') {
        clone.selector = toOneRecord(clone.selectorKV)
        clone.storageClass = ''
      } else if (clone.type !== 'hostpath' && clone.provisioningStrategy === 'storageClass') {
        clone.selector = undefined
      }

      delete (clone as any).provisioningStrategy
      delete (clone as any).selectorKV
      delete (clone as any).capacityAppend
      delete (clone as any).disabled

      return clone
    }) as unknown as Volume[]

    const idleTime: Record<string, string> = {}
    idleTimeConfiguredScopes.value.forEach((scope) => {
      const value = form.idleTime?.[scope]
      if (typeof value === 'number' && Number.isFinite(value) && value > 0) {
        idleTime[scope] = minutesToGoDuration(value)
      }
    })

    const lowUtilization = buildLowUtilization(form.lowUtilization, lowUtilConfiguredScopes.value)

    const { managers, teams, cicdDockerEnabled, ...payload } = form
    // Sent only when the CICD scope is selected and the value is set explicitly or changed,
    // so an untouched workspace keeps following the cluster default
    const cicdDockerPayload = !selectedScopes.value.includes('CICD')
      ? {}
      : isEdit.value
        ? cicdDockerEnabled !== cicdDockerBaseline.value
          ? { cicdDockerEnabled }
          : {}
        : cicdDockerMode.value !== 'default'
          ? { cicdDockerEnabled: cicdDockerMode.value === 'on' }
          : {}

    if ((cicdDockerPayload as { cicdDockerEnabled?: boolean }).cicdDockerEnabled === true) {
      await ElMessageBox.confirm(CICD_DOCKER_RISK_MESSAGE, 'Enable Docker for this workspace?', {
        type: 'warning',
        confirmButtonText: 'Enable Docker',
        cancelButtonText: 'Cancel',
      })
    }

    if (!isEdit.value) {
      // A team id is a DNS-1123 label; teams are bound with the member role here
      const invalidTeam = teams.find((t) => !/^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/.test(t) || t.length > 63)
      if (invalidTeam) {
        ElMessage.error(`Invalid team id: ${invalidTeam}`)
        return
      }
      await addWorkspace({
        ...payload,
        ...cicdDockerPayload,
        ...(teams.length ? { teams: teams.map((name) => ({ name, role: 'member' as const })) } : {}),
        volumes: volumesPayload,
        idleTime,
        lowUtilization,
      })
      ElMessage({ message: 'Create successful', type: 'success' })
    } else {
      const { name: _n, lowUtilization: _l, teams: _t, cicdDockerEnabled: _c, ...payload } = form
      if (!props.wsid) return
      const lowUtilTouched = JSON.stringify(form.lowUtilization) !== lowUtilBaseline.value
      await editWorkspace(props.wsid, {
        ...payload,
        ...cicdDockerPayload,
        volumes: volumesPayload,
        idleTime,
        ...(lowUtilTouched ? { lowUtilization } : {}),
      })
      ElMessage({ message: 'Edit successful', type: 'success' })
    }

    emit('update:visible', false)
    emit('success')
  } catch (err) {
    if (err && typeof err === 'object' && !(err instanceof Error)) {
      const fields = err as Record<string, Array<{ message?: string }>>
      const firstKey = Object.keys(fields)[0]
      const firstMsg = fields[firstKey]?.[0]?.message || 'Invalid form'
      formEl.scrollToField?.(firstKey as any)
      ElMessage.error(firstMsg)
    }
  }
}

// Parse and split capacity return value into val + unit
const CAP_UNITS: CapUnit[] = ['Pi', 'Ti', 'Gi']
const parseCapacity = (raw?: string): { val: string; unit: CapUnit } => {
  if (!raw) return { val: '', unit: 'Pi' }
  const s = String(raw).trim()

  // Match: number (including decimal) + optional space + unit (Gi/Ti/Pi), case-insensitive
  const m = s.match(/^(\d+(?:\.\d+)?)(?:\s*)(Gi|Ti|Pi)?$/i)

  if (!m) {
    // Invalid format: treat all as value, default Pi
    return { val: s.replace(/[^\d.]/g, ''), unit: 'Pi' }
  }

  const val = m[1]
  const unit = m[2] ?? 'Pi'
  const unitNorm = (unit[0].toUpperCase() + unit.slice(1).toLowerCase()) as CapUnit
  return { val, unit: CAP_UNITS.includes(unitNorm) ? unitNorm : 'Pi' }
}

const setInitialFormValues = async () => {
  if (!props.wsid) return

  const res = await getWorkspaceDetail(props.wsid)

  form.name = res.workspaceName
  form.scopes = res.scopes
  form.clusterId = res.clusterId
  form.description = res.description
  form.flavorId = res.flavorId
  form.imageSecretIds = res.imageSecretIds
  form.replica = res.targetNodeCount
  form.queuePolicy = res.queuePolicy
  form.enablePreempt = res.enablePreempt
  form.cicdDockerEnabled = !!res.cicdDockerEnabled
  cicdDockerBaseline.value = form.cicdDockerEnabled
  form.external = !!res.external
  form.isDefault = res.isDefault
  form.managers = res.managers?.map((v: any) => v.id)

  // Parse idleTime from Go duration strings to minutes
  const rawIdleTime = (res as any).idleTime ?? {}
  const parsedIdleTime: Record<string, number | undefined> = {}
  for (const [scope, dur] of Object.entries(rawIdleTime)) {
    parsedIdleTime[scope] = goDurationToMinutes(dur as string)
  }
  form.idleTime = parsedIdleTime

  const parsedLowUtil = parseLowUtilization(
    ((res as any).lowUtilization ?? {}) as Record<string, LowUtilizationPolicy>,
  )
  form.lowUtilization = parsedLowUtil
  lowUtilBaseline.value = JSON.stringify(parsedLowUtil)

  form.volumes = (res.volumes ?? []).map((v: any) => {
    if (v.type === 'hostpath')
      return {
        ...v,
        disabled: !!v.id, // Edit mode: existing volumes are read-only
      }

    // Parse capacity -> capacity + capacityAppend
    const { val, unit } = parseCapacity(v.capacity)

    const hasSelector = v.selector && Object.keys(v.selector).length > 0

    return {
      ...v,
      capacity: val,
      capacityAppend: unit,
      provisioningStrategy: hasSelector ? 'PV Selector' : 'storageClass',
      selectorKV: hasSelector ? toOneKV(v.selector) : undefined,
      disabled: !!v.id,
    }
  })
}

async function loadPersistentVolumes() {
  if (!props.wsid) return
  try {
    const res = (await getPersistentVolumes(props.wsid)) as PersistentVolumeResponse
    const first = res?.items?.[0]
    if (!first) {
      state.pvPrefill = null
      return
    }

    const [key, value] = Object.entries(first.labels ?? {})[0] ?? []
    const { val, unit } = parseCapacity(first.capacity?.storage)
    state.pvPrefill = {
      storageClassName: first.storageClassName,
      labelKV: key && value ? { key, value } : undefined,
      capacity: val ? { value: val, unit } : undefined,
      accessMode: first.accessModes?.[0],
    }
  } catch {
    state.pvPrefill = null
  }
}

function isEditableNewPfs(v: VolumeWithStrategy): v is PfsVolumeWithStrategy {
  return isEdit.value && v?.type === 'pfs' && !v?.disabled
}

function applyPvPrefill(v: VolumeWithStrategy) {
  if (!isEditableNewPfs(v) || !state.pvPrefill) return

  const prefill = state.pvPrefill
  const capacityPrefill = prefill.capacity
  const shouldFillCapacity = !v.capacity && !!capacityPrefill
  v.capacity = shouldFillCapacity ? capacityPrefill.value : v.capacity
  v.capacityAppend = shouldFillCapacity ? capacityPrefill.unit : v.capacityAppend
  v.accessMode = !v.accessMode && prefill.accessMode ? prefill.accessMode : v.accessMode

  const isSelector = v.provisioningStrategy === 'PV Selector'
  const isStorageClass = v.provisioningStrategy === 'storageClass'
  const hasSelector = v.selectorKV?.key || v.selectorKV?.value
  v.selectorKV =
    isSelector && !hasSelector && prefill.labelKV ? { ...prefill.labelKV } : v.selectorKV
  v.storageClass =
    isStorageClass && !v.storageClass && prefill.storageClassName
      ? prefill.storageClassName
      : v.storageClass
}
const initSelectOptions = async () => {
  const flavors = await getNodeFlavors()
  state.flavorOptions = flavors?.items?.map((item: FlavorOptionsType) => item.flavorId)
  const users = await getUserDataList()
  const imageSecrets = await getSecrets({ type: 'image' }).catch(() => ({ items: [] }))

  state.userOptions = users?.items?.map((item: UserSelfData) => ({ id: item.id, name: item.name }))
  form.flavorId = state.flavorOptions?.[0] ?? ''
  state.imageSecretOptions = (imageSecrets?.items ?? []).map(
    (s: any) => s.secretId ?? s.name ?? s.id,
  )
}

onMounted(async () => {
  initSelectOptions()
})

const onOpen = async () => {
  if (isEdit.value) {
    await setInitialFormValues()
    await loadPersistentVolumes()
  } else {
    ruleFormRef.value?.resetFields()
    Object.assign(form, initialForm)
    cicdDockerMode.value = 'default'
    form.teams = []
    initSelectOptions()
    loadTeams()
  }
  await nextTick()
}

const selectedScopes = computed(() => form.scopes ?? [])

// Idle Time: append-style helpers
const idleTimeConfiguredScopes = computed(() =>
  selectedScopes.value.filter((s) => s in form.idleTime),
)
const idleTimeAvailableScopes = computed(() =>
  selectedScopes.value.filter((s) => !(s in form.idleTime)),
)
const addIdleTimeScope = (scope: string) => {
  form.idleTime[scope] = 15
}
const removeIdleTimeScope = (scope: string) => {
  delete form.idleTime[scope]
}

// The loaded policies, to leave them out of an edit that did not change them
const lowUtilBaseline = ref('')
// The switch value loaded in edit mode, and the choice made on create
const userStore = useUserStore()
// Only system administrators may change the privileged Docker sidecar of a workspace
const canSetCicdDocker = computed(() => userStore.isManager)
const CICD_DOCKER_RISK_MESSAGE =
  'The Docker daemon sidecar runs as a privileged container in every hosted GitHub runner pod of this workspace. ' +
  'GitHub workflow code in these runners can use it to gain root access to the node and reach other workloads on it. ' +
  'Enable it only for a workspace whose repositories and workflows are fully trusted.'
const cicdDockerBaseline = ref(false)
const cicdDockerMode = ref<'default' | 'on' | 'off'>('default')
const lowUtilConfiguredScopes = computed(() =>
  selectedScopes.value.filter((s) => s in form.lowUtilization),
)
const lowUtilAvailableScopes = computed(() =>
  selectedScopes.value.filter((s) => !(s in form.lowUtilization)),
)
const addLowUtilScope = (scope: string) => {
  form.lowUtilization[scope] = newLowUtilizationEntry()
}
const removeLowUtilScope = (scope: string) => {
  delete form.lowUtilization[scope]
}
const addLowUtilRule = (scope: string) => {
  form.lowUtilization[scope].rules.push({ threshold: 5, window: 60 })
}
const removeLowUtilRule = (scope: string, index: number) => {
  form.lowUtilization[scope].rules.splice(index, 1)
}

// Watch volumes strategy and KV changes
watch(
  () => form.volumes,
  (vols: VolumeWithStrategy[]) => {
    if (!Array.isArray(vols)) return
    vols.forEach((v: VolumeWithStrategy) => {
      if (v.provisioningStrategy === 'PV Selector') {
        if (!v.selectorKV) v.selectorKV = { key: '', value: '' } as SelectorKV
        v.storageClass = ''
      } else if (v.provisioningStrategy === 'storageClass') {
        v.selector = undefined
        v.selectorKV = undefined
      }
      applyPvPrefill(v)
    })
  },
  { deep: true, immediate: true },
)
</script>

<style>
.el-drawer__header {
  padding: 12px 24px 4px;
  margin-bottom: 0;
}
.el-drawer__title {
  font-size: 18px;
  font-weight: 600;
}
.el-drawer__body {
  padding-bottom: 0;
}
</style>

<style scoped>
.drawer-body {
  overflow-y: auto;
}

.section-card {
  background: var(--el-bg-color-overlay);
  border-radius: 10px;
  padding: 14px 16px 10px;
  margin-bottom: 20px;
  border: 1px solid var(--el-border-color-lighter);
  box-shadow:
    0 2px 8px rgba(0, 0, 0, 0.08),
    0 1px 3px rgba(0, 0, 0, 0.04);
}

html.dark .section-card {
  border: 1px solid rgba(255, 255, 255, 0.03);
  box-shadow:
    0 12px 35px rgba(0, 0, 0, 0.55),
    0 0 0 1px rgba(0, 0, 0, 0.7);
}

.section-card:hover {
  box-shadow:
    0 4px 12px rgba(0, 0, 0, 0.12),
    0 2px 6px rgba(0, 0, 0, 0.06);
  transform: translateY(-1px);
  transition: all 0.16s ease-out;
}

html.dark .section-card:hover {
  box-shadow:
    0 14px 40px rgba(0, 0, 0, 0.55),
    0 0 1px rgba(0, 0, 0, 0.9);
}

.section-header {
  display: flex;
  align-items: flex-start;
  gap: 8px;
  margin-bottom: 10px;
}

.section-bar {
  width: 4px;
  height: 18px;
  border-radius: 999px;
  margin-top: 2px;
  background-color: var(--safe-primary);
}

.section-title {
  font-size: 15px;
  font-weight: 600;
  line-height: 1.2;
}

.section-subtitle {
  margin-top: 2px;
  font-size: 12px;
  color: var(--el-text-color-secondary);
}

.volume-card {
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 8px;
}

.drawer-footer {
  display: flex;
  justify-content: flex-end;
  gap: 12px;
  padding: 10px 24px;
  border-top: 1px solid var(--el-border-color-lighter);
}

.limit-entries {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
}

.limit-row {
  display: inline-flex;
  align-items: center;
  gap: 4px;
}

.limit-input {
  width: 100px;
}

.low-util-row {
  flex-wrap: wrap;
}

.low-util-entry {
  display: flex;
  flex-direction: column;
  align-items: flex-start;
  gap: 4px;
  width: 100%;
}

.low-util-rule {
  margin-left: 16px;
}

.limit-unit {
  font-size: 12px;
  color: var(--el-text-color-secondary);
}
</style>
