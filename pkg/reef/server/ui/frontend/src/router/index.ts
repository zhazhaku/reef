import { createRouter, createWebHashHistory } from 'vue-router'

const router = createRouter({
  // R1-A: hash 模式，避免 /ui/dist/ 下刷新 404
  history: createWebHashHistory('/ui/dist/'),
  routes: [
    {
      path: '/',
      name: 'workspace',
      component: () => import('../views/WorkspaceView.vue'),
      meta: { title: '工作台' },
    },
    {
      path: '/threads/:taskId',
      name: 'thread',
      component: () => import('../views/ThreadView.vue'),
      props: true,
      meta: { title: 'Thread' },
    },
    {
      path: '/tasks',
      name: 'tasks',
      component: () => import('../views/TasksView.vue'),
      meta: { title: '任务' },
    },
    {
      // 画布：只读渲染白板账本里 fold 出来的流程图。
      path: '/flow',
      name: 'flow',
      component: () => import('../views/FlowView.vue'),
      meta: { title: '画布' },
    },
    {
      // 任务白板：状态由 /api/v2/board/* 的事件日志重放得出
      path: '/board',
      name: 'board',
      component: () => import('../views/BoardView.vue'),
      meta: { title: '白板' },
    },
    {
      // R2-A：LHT 目标总览页（真实数据接入）
      path: '/lht',
      name: 'lht',
      component: () => import('../views/LHTListView.vue'),
      meta: { title: 'LHT 目标' },
    },
    {
      path: '/settings',
      name: 'settings',
      component: () => import('../views/SettingsView.vue'),
      meta: { title: '设置' },
    },
    {
      path: '/:pathMatch(.*)*',
      redirect: '/',
    },
  ],
})

export default router
