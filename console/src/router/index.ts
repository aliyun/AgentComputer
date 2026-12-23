import { createRouter, createWebHistory } from 'vue-router'
import { authed } from '@/stores/auth'

const routes = [
  {
    path: '/login',
    name: 'login',
    component: () => import('@/views/LoginView.vue'),
    meta: { public: true },
  },
  {
    path: '/',
    component: () => import('@/layouts/AppShell.vue'),
    children: [
      { path: '', name: 'overview', component: () => import('@/views/OverviewView.vue') },
      { path: 'execution', name: 'execution', component: () => import('@/views/ExecutionView.vue') },
      { path: 'tools', name: 'tools', component: () => import('@/views/ToolsView.vue') },
      { path: 'mcp', name: 'mcp', component: () => import('@/views/McpServersView.vue') },
      { path: 'logs', name: 'logs', component: () => import('@/views/LogsView.vue') },
      { path: 'settings', name: 'settings', component: () => import('@/views/SettingsView.vue') },
      { path: 'secrets', name: 'secrets', component: () => import('@/views/SecretsView.vue') },
      { path: 'api-debug', name: 'api-debug', component: () => import('@/views/ApiDebugView.vue') },
    ],
  },
  // Deep links the console does not own — an old bookmark to /admin/dashboard,
  // say — land on the overview rather than a blank shell.
  { path: '/:pathMatch(.*)*', redirect: '/' },
]

export const router = createRouter({
  // Matches the Go mount point and Vite's base. The server serves index.html for
  // every unmatched path under /admin/, which is what makes deep links work.
  history: createWebHistory('/admin/'),
  routes,
})

router.beforeEach((to) => {
  if (!authed.value && !to.meta.public) {
    return { name: 'login', query: { next: to.fullPath } }
  }
  if (authed.value && to.name === 'login') {
    return { name: 'overview' }
  }
  return true
})
