<script setup lang="ts">
import { computed } from 'vue'

type MeterSize = 'sm' | 'md'

const props = withDefaults(
  defineProps<{
    /** 已用 token 数。 */
    used: number
    /** 上限 token 数。 */
    limit: number
    /** 可读标签（显示在环下方）。 */
    label?: string
    /** 尺寸：sm 96px / md 128px。 */
    size?: MeterSize
  }>(),
  {
    label: '',
    size: 'md',
  },
)

/** 环形半径 / 圆周长（md 96、sm 72 视口内缩放）。 */
const SIZE_PX = computed(() => (props.size === 'sm' ? 96 : 128))
const STROKE = 8
const RADIUS = computed(() => (SIZE_PX.value - STROKE) / 2)
const CIRCUMFERENCE = computed(() => 2 * Math.PI * RADIUS.value)

/** 用量百分比（0-100）。limit<=0 时视为数据不可用。 */
const percent = computed(() => {
  if (props.limit <= 0 || props.used < 0) return 0
  return Math.min(100, Math.max(0, Math.round((props.used / props.limit) * 100)))
})

/** 数据不可用（limit=0 且 used=0 视为无数据，显示「—」）。 */
const unavailable = computed(() => props.limit <= 0)

/** 圆环偏移量（svg stroke-dashoffset）。 */
const dashOffset = computed(() => {
  if (unavailable.value) return CIRCUMFERENCE.value
  return CIRCUMFERENCE.value * (1 - percent.value / 100)
})

/** 颜色分级：<60% accent、60-85% warning、>85% danger。 */
const tone = computed(() => {
  if (unavailable.value) return 'text-text/40'
  const p = percent.value
  if (p > 85) return 'text-danger'
  if (p >= 60) return 'text-warning'
  return 'text-accent'
})

const strokeClass = computed(() => {
  if (unavailable.value) return 'stroke-text/20'
  const p = percent.value
  if (p > 85) return 'stroke-danger'
  if (p >= 60) return 'stroke-warning'
  return 'stroke-accent'
})

const displayText = computed(() => {
  if (unavailable.value) return '—'
  return `${percent.value}%`
})

const displayDetail = computed(() => {
  if (unavailable.value) return '不可用'
  return `${props.used.toLocaleString()} / ${props.limit.toLocaleString()}`
})
</script>

<template>
  <div class="inline-flex flex-col items-center gap-1" :data-testid="'context-meter-' + size">
    <svg
      :width="SIZE_PX"
      :height="SIZE_PX"
      viewBox="0 0 128 128"
      role="img"
      :aria-label="label ? label + ' 用量 ' + displayText : '上下文用量 ' + displayText"
      class="block"
    >
      <!-- 背景环 -->
      <circle
        cx="64"
        cy="64"
        :r="RADIUS"
        fill="none"
        stroke-width="8"
        class="stroke-border"
      />
      <!-- 用量环 -->
      <circle
        cx="64"
        cy="64"
        :r="RADIUS"
        fill="none"
        stroke-width="8"
        stroke-linecap="round"
        :stroke-dasharray="CIRCUMFERENCE"
        :stroke-dashoffset="dashOffset"
        :class="strokeClass"
        :style="{ transform: 'rotate(-90deg)', transformOrigin: '50% 50%' }"
      />
      <!-- 居中文本 -->
      <text
        x="64"
        y="60"
        text-anchor="middle"
        class="fill-text text-2xl font-semibold"
        :class="tone"
      >
        {{ displayText }}
      </text>
      <text
        x="64"
        y="82"
        text-anchor="middle"
        class="fill-text/50 text-[10px]"
      >
        {{ displayDetail }}
      </text>
    </svg>
    <span v-if="label" class="text-xs text-text/70">{{ label }}</span>
  </div>
</template>
