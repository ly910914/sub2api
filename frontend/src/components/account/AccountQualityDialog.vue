<template>
  <BaseDialog
    :show="true" :title="t('admin.accounts.openai.qualityTitle', { name: account.name })" width="wide"
    :close-on-escape="!saving" :show-close-button="!saving" @close="emit('close')"
  >
    <div class="grid gap-6 text-sm text-gray-800 dark:text-dark-100 sm:grid-cols-2">
      <section class="min-w-0 space-y-5">
        <dl class="flex items-start gap-3 border-b border-gray-200 pb-4 dark:border-dark-600">
          <div class="mr-auto">
            <dt class="input-label">{{ q('latest') }}</dt>
            <dd class="flex items-center gap-1.5 text-lg font-semibold" :class="qualityStateColor(running ? undefined : result?.state)" role="status">
              <Icon :name="running ? 'refresh' : result?.state === 'passed' ? 'checkCircle' : result?.state === 'failed' ? 'xCircle' : 'infoCircle'" size="sm" :class="{ 'animate-spin': running }" />
              {{ running ? t('admin.accounts.openai.qualityRunning') : q('states.' + (result?.state ?? 'untested')) }}
            </dd>
          </div>
          <div class="min-w-0 text-right">
            <dt class="input-label">{{ q('answer') }}</dt>
            <dd class="break-all text-xl font-semibold tabular-nums" :class="qualityStateColor(result?.state)">{{ result?.answer || '—' }}</dd>
          </div>
          <div class="border-l border-gray-200 pl-3 text-right dark:border-dark-600">
            <dt class="input-label">{{ q('expected') }}</dt>
            <dd class="text-xl font-semibold tabular-nums text-gray-500 dark:text-dark-300">21</dd>
          </div>
        </dl>
        <dl class="grid grid-cols-[1fr_auto] gap-4">
          <div class="col-span-2"><dt class="input-label">{{ q('model') }}</dt><dd>{{ result ? (result.model || 'gpt-6-astra') : '—' }}</dd></div>
          <div><dt class="input-label">{{ q('completed') }}</dt><dd>{{ result ? formatDateTime(result.checked_at) : '—' }}</dd></div>
          <div><dt class="input-label">{{ q('duration') }}</dt><dd>{{ result?.duration_ms != null ? t('admin.accounts.openai.qualityDetails.seconds', { n: (result.duration_ms / 1000).toFixed(1) }) : '—' }}</dd></div>
        </dl>
        <details class="text-sm">
          <summary class="cursor-pointer text-primary-600 dark:text-primary-400">{{ q('raw') }}</summary>
          <pre v-if="result?.raw_text" class="mt-2 max-h-48 overflow-auto whitespace-pre-wrap break-words rounded-lg bg-gray-50 p-3 text-xs dark:bg-dark-700">{{ result.raw_text }}</pre>
          <p v-else class="input-hint">{{ q('rawUnavailable') }}</p>
          <p v-if="result?.raw_truncated" class="input-hint">{{ q('truncated') }}</p>
        </details>
        <details open>
          <summary class="cursor-pointer text-gray-600 dark:text-dark-300">{{ q('lastValid') }}</summary>
          <div v-if="lastValid" class="mt-2 rounded-lg bg-gray-50 px-3 py-2 dark:bg-dark-700">
            <p class="text-sm font-medium">{{ q('states.' + lastValid.state) }} · {{ q('answer') }} {{ lastValid.answer }}</p>
            <p class="input-hint">{{ formatDateTime(lastValid.checked_at) }}</p>
          </div>
          <p v-else class="input-hint">{{ q('noValid') }}</p>
        </details>
      </section>

      <section class="space-y-5 border-t border-gray-200 pt-5 sm:border-l sm:border-t-0 sm:pl-6 sm:pt-0 dark:border-dark-600">
        <div class="flex items-center justify-between border-b border-gray-200 pb-3 dark:border-dark-600">
          <h4 class="font-semibold">{{ q('trigger') }}</h4>
          <Toggle :model-value="enabled" :aria-label="q('trigger')" :disabled="saving" @update:model-value="saveEnabled" />
        </div>
        <div><p class="input-label">{{ q('fixedModel') }}</p><p>gpt-6-astra</p></div>
        <form class="space-y-2" @submit.prevent="saveInterval">
          <label class="input-label" :for="'quality-interval-' + account.id">{{ t('admin.accounts.openai.qualityInterval') }}</label>
          <div class="flex gap-2">
            <input :id="'quality-interval-' + account.id" v-model.number="draftInterval" class="input min-w-0 flex-1" type="number" min="1" max="1440" step="1" required :disabled="running || saving" />
            <button v-if="dirty" class="btn btn-secondary" :disabled="!validInterval || saving || running">{{ t('common.save') }}</button>
          </div>
        </form>
        <div class="border-t border-gray-200 pt-4 dark:border-dark-600">
          <p class="input-label">{{ q('next') }}</p>
          <p>{{ nextLabel }}</p>
          <p v-if="enabled && account.extra?.openai_quality_paused" class="input-hint">{{ q('recovery') }}</p>
        </div>
      </section>
    </div>

    <template #footer>
      <div class="flex w-full flex-wrap items-center justify-between gap-3">
        <button type="button" class="text-xs text-primary-600 dark:text-primary-400" :aria-expanded="showRules" @click="showRules = !showRules">{{ q('rules') }}</button>
        <span class="mr-auto text-xs text-gray-500 dark:text-dark-300">{{ q('quota') }}</span>
        <button type="button" class="btn btn-primary" :disabled="running || saving || dirty || !canRun" @click="run">
          <Icon :name="running ? 'refresh' : 'play'" size="sm" :class="{ 'animate-spin': running }" />
          {{ t(running ? 'admin.accounts.openai.qualityRunning' : 'admin.accounts.openai.qualityRun') }}
        </button>
        <p v-if="showRules" class="w-full text-xs text-gray-600 dark:text-dark-300">{{ q('rulesText') }}</p>
      </div>
    </template>
  </BaseDialog>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import BaseDialog from '@/components/common/BaseDialog.vue'
import Toggle from '@/components/common/Toggle.vue'
import Icon from '@/components/icons/Icon.vue'
import { adminAPI } from '@/api/admin'
import { useAppStore } from '@/stores/app'
import type { Account } from '@/types'
import { extractApiErrorMessage } from '@/utils/apiError'
import { formatDateTime } from '@/utils/format'
import { canRunAccountQuality, qualityStateColor } from './accountQuality'

const props = defineProps<{ account: Account; now: number; running: boolean }>()
const emit = defineEmits<{
  close: []
  intervalChanged: [id: number, minutes: number, enabled?: boolean]
  run: [id: number]
}>()
const { t } = useI18n()
const appStore = useAppStore()
const q = (key: string) => t('admin.accounts.openai.qualityDetails.' + key)
const result = computed(() => props.account.extra?.openai_quality_result)
const lastValid = computed(() => result.value?.last_valid ??
  (result.value?.state === 'passed' || result.value?.state === 'failed' ? result.value : undefined))
const interval = computed(() => props.account.extra?.openai_quality_interval_minutes ?? 1)
const enabled = computed(() => props.account.extra?.openai_quality_enabled === true)
const draftInterval = ref<number | string>(interval.value)
watch(interval, (minutes, previous) => { if (draftInterval.value === previous) draftInterval.value = minutes })
const dirty = computed(() => draftInterval.value !== interval.value)
const validInterval = computed(() => Number.isInteger(draftInterval.value) && Number(draftInterval.value) >= 1 && Number(draftInterval.value) <= 1440)
const saving = ref(false)
const showRules = ref(false)
const canRun = computed(() => canRunAccountQuality(props.account))
const nextLabel = computed(() => {
  if (!canRun.value) return enabled.value ? q('paused') : q('disabled')
  const recovering = props.account.extra?.openai_quality_paused === true
  const due = Date.parse(props.account.extra?.openai_quality_started_at ?? '') + (recovering ? 1 : interval.value) * 60_000
  if (due > props.now) return t('admin.accounts.openai.qualityDetails.' + (recovering ? 'retryAt' : 'after'), { at: formatDateTime(new Date(due)) })
  return q(recovering ? 'retryDue' : 'waiting')
})
async function saveInterval() {
  if (saving.value || props.running || !validInterval.value || !dirty.value) return
  await saveSettings(Number(draftInterval.value))
}
async function saveEnabled(value: boolean) {
  if (!saving.value) await saveSettings(interval.value, value)
}
async function saveSettings(minutes: number, value?: boolean) {
  saving.value = true
  try {
    const saved = await adminAPI.accounts.setQualityCheckInterval(props.account.id, minutes, value)
    emit('intervalChanged', props.account.id, saved, value)
  } catch (error) {
    appStore.showError(extractApiErrorMessage(error, t('common.error')))
  } finally {
    saving.value = false
  }
}
function run() {
  if (canRun.value && !props.running && !dirty.value && !saving.value) emit('run', props.account.id)
}
</script>
