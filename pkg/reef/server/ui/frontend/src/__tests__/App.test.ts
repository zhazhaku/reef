/**
 * App.test.ts — 左侧菜单折叠/展开 + localStorage 持久化。
 *
 * 覆盖：默认展开（w-56 + 文字可见）、点击折叠（w-12 + 文字隐藏 + 持久化）、
 * 再次点击展开恢复、localStorage 折叠标记初始即折叠。
 */
import { describe, it, expect, beforeEach } from 'vitest'
import { mount } from '@vue/test-utils'
import App from '@/App.vue'

function makeMount() {
  return mount(App, {
    global: {
      stubs: {
        RouterLink: { template: '<a><slot /></a>' },
        RouterView: { template: '<div />' },
      },
    },
  })
}

describe('App 左侧菜单折叠', () => {
  beforeEach(() => {
    localStorage.clear()
  })

  it('默认展开：aside 宽度 w-56，logo 文字与 nav 标签可见', () => {
    const wrapper = makeMount()
    expect(wrapper.find('[data-testid="app-sidebar"]').classes()).toContain('w-56')
    expect(wrapper.text()).toContain('Reef UI')
    expect(wrapper.text()).toContain('工作台')
    expect(wrapper.text()).toContain('设置')
  })

  it('点击折叠按钮 → 菜单收起（w-12、logo 文字隐藏、nav 标签隐藏），localStorage 持久化', async () => {
    const wrapper = makeMount()
    await wrapper.get('[data-testid="sidebar-toggle"]').trigger('click')
    const aside = wrapper.find('[data-testid="app-sidebar"]')
    expect(aside.classes()).toContain('w-12')
    expect(aside.classes()).not.toContain('w-56')
    // logo 文字（v-if=false）不渲染：header 内不再有 Reef UI。
    expect(wrapper.find('[data-testid="app-sidebar-header"]').text()).not.toContain('Reef UI')
    // nav 标签（v-show=false）display:none。
    const labels = wrapper.findAll('nav a span:nth-child(2)')
    expect(labels.length).toBeGreaterThan(0)
    for (const label of labels) {
      expect((label.element.getAttribute('style') ?? '').includes('display: none')).toBe(true)
    }
    // 底部版本文字 v-show=false。
    expect(
      (wrapper.find('[data-testid="app-sidebar"] div:last-child').element.getAttribute('style') ?? '').includes('display: none'),
    ).toBe(true)
    expect(localStorage.getItem('reef-ui-sidebar-collapsed')).toBe('1')
  })

  it('再次点击 → 展开并固定（恢复 w-56、文字可见）', async () => {
    const wrapper = makeMount()
    await wrapper.get('[data-testid="sidebar-toggle"]').trigger('click') // 折叠
    await wrapper.get('[data-testid="sidebar-toggle"]').trigger('click') // 展开
    const aside = wrapper.find('[data-testid="app-sidebar"]')
    expect(aside.classes()).toContain('w-56')
    expect(aside.classes()).not.toContain('w-12')
    expect(wrapper.text()).toContain('Reef UI')
    expect(wrapper.text()).toContain('工作台')
    expect(localStorage.getItem('reef-ui-sidebar-collapsed')).toBe('0')
  })

  it('localStorage 有折叠标记（"1"）时初始即折叠', () => {
    localStorage.setItem('reef-ui-sidebar-collapsed', '1')
    const wrapper = makeMount()
    const aside = wrapper.find('[data-testid="app-sidebar"]')
    expect(aside.classes()).toContain('w-12')
    expect(aside.classes()).not.toContain('w-56')
    // logo 文字（v-if=false）不渲染：header 内不再有 Reef UI。
    expect(wrapper.find('[data-testid="app-sidebar-header"]').text()).not.toContain('Reef UI')
  })
})
