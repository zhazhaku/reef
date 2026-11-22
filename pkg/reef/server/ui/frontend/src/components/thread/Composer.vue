<script setup lang="ts">
/**
 * Composer.vue — 命令输入框（对标 t3code ChatComposer）。
 *
 * textarea 多行输入：Enter 发送、Shift+Enter 换行；
 * 输入 `/` 时展示命令菜单浮层（占位命令，点击插入）。
 * Emits: send(content: string)。
 */
import { computed, nextTick, ref } from 'vue'
import BaseButton from '@/components/ui/BaseButton.vue'

const props = withDefaults(
  defineProps<{
    disabled?: boolean
  }>(),
  {
    disabled: false,
  },
)

const emit = defineEmits<{
  (e: 'send', content: string): void
}>()

const draft = ref('')
const textareaRef = ref<HTMLTextAreaElement | null>(null)
const showCommandMenu = ref(false)

const COMMANDS: ReadonlyArray<{ prefix: string; label: string; hint: string }> = [
  { prefix: '/lht new', label: '/lht new', hint: '创建 LHT 目标' },
  { prefix: '/task', label: '/task', hint: '任务操作' },
  { prefix: '/status', label: '/status', hint: '查看状态' },
  { prefix: '/help', label: '/help', hint: '帮助' },
]

const canSend = computed(() => draft.value.trim().length > 0 && !props.disabled)

/** 当前输入是否为命令开头（仅草稿首字符为 / 且全文为命令形态时展示）。 */
const isCommandDraft = computed(() => draft.value.startsWith('/') && !draft.value.includes('\n'))

function handleKeydown(e: KeyboardEvent): void {
  if (props.disabled) return

  if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) {
    e.preventDefault()
    send()
    return
  }
  if (e.key === 'Escape') {
    showCommandMenu.value = false
  }
}

function updateMenu(): void {
  showCommandMenu.value = isCommandDraft.value
}

function insertCommand(cmd: { prefix: string; label: string }): void {
  draft.value = `${cmd.prefix} `
  showCommandMenu.value = false
  void nextTick(() => {
    textareaRef.value?.focus()
  })
}

function send(): void {
  const content = draft.value.trim()
  if (!content || props.disabled) return
  emit('send', content)
  draft.value = ''
  showCommandMenu.value = false
}
</script>

<template>
  <div class="relative border-t border-border bg-surface p-3">
    <!-- 命令菜单浮层 -->
    <div
      v-if="showCommandMenu"
      class="absolute bottom-full left-3 z-10 mb-2 w-64 overflow-hidden rounded-lg border border-border bg-surface shadow-lg"
      data-testid="command-menu"
    >
      <div class="border-b border-border px-3 py-1.5 text-xs text-text/50">命令</div>
      <ul>
        <li
          v-for="cmd in COMMANDS"
          :key="cmd.prefix"
          class="flex cursor-pointer items-center justify-between px-3 py-2 text-sm hover:bg-accent/10"
          role="button"
          @click="insertCommand(cmd)"
        >
          <span class="font-medium text-text">{{ cmd.label }}</span>
          <span class="text-xs text-text/40">{{ cmd.hint }}</span>
        </li>
      </ul>
    </div>

    <div class="flex items-end gap-2">
      <textarea
        ref="textareaRef"
        v-model="draft"
        rows="2"
        class="max-h-40 flex-1 resize-none rounded-md border border-border bg-bg px-3 py-2 text-sm text-text placeholder:text-text/40 focus:outline-none focus:ring-2 focus:ring-accent/50"
        placeholder="输入消息，/ 查看命令…（Enter 发送，Shift+Enter 换行）"
        :disabled="props.disabled"
        @keydown="handleKeydown"
        @input="updateMenu"
        @focus="updateMenu"
      />
      <BaseButton :disabled="!canSend" @click="send">发送</BaseButton>
    </div>
  </div>
</template>
