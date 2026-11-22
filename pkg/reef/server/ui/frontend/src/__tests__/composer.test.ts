/**
 * composer.test.ts — Composer 输入框行为测试（R2-C）。
 *
 * 覆盖：空内容禁用发送按钮、Enter 触发 send、Shift+Enter 不触发、
 * 输入 / 展示命令菜单。
 */
import { describe, it, expect } from 'vitest'
import { mount } from '@vue/test-utils'
import Composer from '@/components/thread/Composer.vue'

describe('Composer 发送按钮与键盘', () => {
  it('空内容时发送按钮禁用；输入内容后启用', async () => {
    const wrapper = mount(Composer)
    const btn = wrapper.get('button')
    expect(btn.attributes('disabled')).toBeDefined()

    await wrapper.get('textarea').setValue('hello')
    expect(wrapper.get('button').attributes('disabled')).toBeUndefined()
  })

  it('Enter 触发 send emit（内容去空白）并清空输入', async () => {
    const wrapper = mount(Composer)
    await wrapper.get('textarea').setValue(' 你好 world ')
    await wrapper.get('textarea').trigger('keydown', { key: 'Enter', shiftKey: false })
    expect(wrapper.emitted('send')).toHaveLength(1)
    expect(wrapper.emitted('send')?.[0]).toEqual(['你好 world'])
    expect((wrapper.get('textarea').element as HTMLTextAreaElement).value).toBe('')
  })

  it('Shift+Enter 不触发 send emit', async () => {
    const wrapper = mount(Composer)
    await wrapper.get('textarea').setValue('multi\nline')
    await wrapper.get('textarea').trigger('keydown', { key: 'Enter', shiftKey: true })
    expect(wrapper.emitted('send')).toBeUndefined()
  })

  it('输入 / 时展示命令菜单，点击命令项插入文本并关闭', async () => {
    const wrapper = mount(Composer)
    await wrapper.get('textarea').setValue('/')
    expect(wrapper.find('[data-testid="command-menu"]').exists()).toBe(true)

    const menu = wrapper.find('[data-testid="command-menu"]')
    const items = menu.findAll('li')
    expect(items.length).toBeGreaterThanOrEqual(3)

    await items[0].trigger('click')
    expect(wrapper.find('[data-testid="command-menu"]').exists()).toBe(false)
    expect((wrapper.get('textarea').element as HTMLTextAreaElement).value).toContain('/')
  })

  it('disabled=true 时发送按钮始终禁用且 Enter 不发送', async () => {
    const wrapper = mount(Composer, { props: { disabled: true } })
    await wrapper.get('textarea').setValue('hi')
    expect(wrapper.get('button').attributes('disabled')).toBeDefined()
    await wrapper.get('textarea').trigger('keydown', { key: 'Enter', shiftKey: false })
    expect(wrapper.emitted('send')).toBeUndefined()
  })
})
