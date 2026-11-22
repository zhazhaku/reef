import { fileURLToPath, URL } from 'node:url'
import { defineConfig } from 'vitest/config'
import vue from '@vitejs/plugin-vue'

// R1-A: 构建产物输出到 ../static/dist（Go embed 目录），base 固定 /ui/dist/
// 对应后端 /ui/ 路由下的挂载点（见 pkg/reef/server/ui/ui.go）。
// P2-C: vitest 测试配置（environment: jsdom；@ alias 复用）。
export default defineConfig({
  base: '/ui/dist/',
  plugins: [vue()],
  resolve: {
    alias: {
      '@': fileURLToPath(new URL('./src', import.meta.url)),
    },
  },
  build: {
    outDir: '../static/dist',
    emptyOutDir: true,
  },
  test: {
    environment: 'jsdom',
    globals: true,
    include: ['src/**/*.test.ts'],
  },
})
