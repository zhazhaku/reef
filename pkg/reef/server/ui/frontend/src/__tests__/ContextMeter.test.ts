/**
 * ContextMeter.test.ts — 上下文用量环组件单测。
 *
 * 覆盖：百分比计算、颜色分级（<60% accent / 60-85% warning / >85% danger）、
 * size prop、limit<=0 数据不可用显示「—」。
 */
import { describe, it, expect } from 'vitest'
import { mount } from '@vue/test-utils'
import ContextMeter from '@/components/agent/ContextMeter.vue'

function meterText(wrapper: ReturnType<typeof mount>) {
  return wrapper.find('svg').text()
}

describe('ContextMeter 百分比计算', () => {
  it('used/limit 计算正确百分比（50%）', () => {
    const wrapper = mount(ContextMeter, { props: { used: 5000, limit: 10000 } })
    expect(meterText(wrapper)).toContain('50%')
  })

  it('超过 limit 时封顶 100%', () => {
    const wrapper = mount(ContextMeter, { props: { used: 12000, limit: 10000 } })
    expect(meterText(wrapper)).toContain('100%')
  })
})

describe('ContextMeter 颜色分级', () => {
  it('使用量 <60% 使用 accent 色', () => {
    const wrapper = mount(ContextMeter, { props: { used: 1000, limit: 10000 } })
    const ring = wrapper.find('circle[stroke-dasharray]')
    expect(ring.classes()).toContain('stroke-accent')
  })

  it('使用量 60-85% 使用 warning 色', () => {
    const wrapper = mount(ContextMeter, { props: { used: 7000, limit: 10000 } })
    const ring = wrapper.find('circle[stroke-dasharray]')
    expect(ring.classes()).toContain('stroke-warning')
  })

  it('使用量 >85% 使用 danger 色', () => {
    const wrapper = mount(ContextMeter, { props: { used: 9000, limit: 10000 } })
    const ring = wrapper.find('circle[stroke-dasharray]')
    expect(ring.classes()).toContain('stroke-danger')
  })
})

describe('ContextMeter 尺寸与不可用', () => {
  it('size=sm 使用小尺寸（96px），size=md 使用大尺寸（128px）', () => {
    const sm = mount(ContextMeter, { props: { used: 1, limit: 10, size: 'sm' } })
    expect(sm.get('svg').attributes('width')).toBe('96')
    const md = mount(ContextMeter, { props: { used: 1, limit: 10, size: 'md' } })
    expect(md.get('svg').attributes('width')).toBe('128')
  })

  it('limit<=0 时显示「—」且不显示百分比', () => {
    const wrapper = mount(ContextMeter, { props: { used: 0, limit: 0 } })
    expect(meterText(wrapper)).toContain('—')
    expect(meterText(wrapper)).not.toContain('%')
  })

  it('label prop 渲染在环下方', () => {
    const wrapper = mount(ContextMeter, { props: { used: 1, limit: 10, label: '对话窗口' } })
    expect(wrapper.text()).toContain('对话窗口')
  })
})
