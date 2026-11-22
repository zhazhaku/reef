<script setup lang="ts">
import { computed, ref } from 'vue'
import BaseButton from '@/components/ui/BaseButton.vue'
import BaseCard from '@/components/ui/BaseCard.vue'
import BaseBadge from '@/components/ui/BaseBadge.vue'
import Spinner from '@/components/ui/Spinner.vue'
import EmptyState from '@/components/ui/EmptyState.vue'
import { useLHTStore } from '@/stores/lhtStore'
import type { LHTGoalDetail, LHTOperationResult } from '@/types/lht'

const props = defineProps<{
  goal: LHTGoalDetail | null
}>()

const emit = defineEmits<{
  (e: 'replied', result: LHTOperationResult): void
}>()

const store = useLHTStore()

const content = ref('')
const submitting = ref(false)
const resultState = ref<'success' | 'error' | null>(null)
const resultMessage = ref('')

const canSubmit = computed(() => content.value.trim().length > 0 && !submitting.value)

/** 当前需要回答的 prompt 文本（优先取 goal 描述，后续 gate 元数据可扩展）。 */
const promptText = computed(() => {
  const desc = props.goal?.description?.trim()
  return desc && desc.length > 0 ? desc : '请补充该 LHT 目标的必要信息。'
})

async function handleSubmit(): Promise<void> {
  if (!props.goal || !canSubmit.value) return
  submitting.value = true
  resultState.value = null
  resultMessage.value = ''
  try {
    // P0-4 砍门后仅保留 plan gate；问答动作固定为 answer。
    const result = await store.reply(props.goal.goal_id, 'plan', 'answer', content.value.trim())
    resultState.value = result.ok ? 'success' : 'error'
    resultMessage.value = result.message ?? (result.ok ? '已提交回复' : '提交失败')
    if (result.ok) content.value = ''
    emit('replied', result)
  } catch (err) {
    resultState.value = 'error'
    resultMessage.value = err instanceof Error ? err.message : String(err)
  } finally {
    submitting.value = false
  }
}
</script>

<template>
  <BaseCard v-if="goal">
    <template #header>待回复</template>

    <div class="space-y-3">
      <p class="text-sm text-text/80">{{ promptText }}</p>

      <textarea
        v-model="content"
        rows="3"
        class="w-full resize-y rounded-md border border-border bg-bg px-3 py-2 text-sm text-text placeholder:text-text/40 focus:outline-none focus:ring-2 focus:ring-accent/50"
        placeholder="输入回复内容…"
        :disabled="submitting"
      />

      <div class="flex items-center gap-2">
        <BaseButton
          variant="primary"
          :disabled="!canSubmit"
          @click="handleSubmit"
        >
          <span class="inline-flex items-center gap-1.5">
            <Spinner v-if="submitting" size="sm" />
            <span>{{ submitting ? '提交中…' : '提交回复' }}</span>
          </span>
        </BaseButton>

        <span v-if="resultState" class="text-xs">
          <BaseBadge :tone="resultState === 'success' ? 'success' : 'danger'">
            {{ resultMessage }}
          </BaseBadge>
        </span>
      </div>
    </div>
  </BaseCard>
  <EmptyState v-else title="暂无待回复目标" description="当前没有需要回复的 LHT 目标。" />
</template>
