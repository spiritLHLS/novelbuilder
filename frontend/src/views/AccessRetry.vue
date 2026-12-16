<template>
  <main class="access-retry">
    <p role="status">暂时无法验证访问权限，请检查连接后重试。</p>
    <el-button type="primary" :loading="retrying" @click="retry">重试</el-button>
  </main>
</template>

<script setup lang="ts">
import { ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
const route = useRoute(), router = useRouter(), retrying = ref(false)
async function retry() {
  if (retrying.value) return
  retrying.value = true
  const path = typeof route.query.redirect === 'string' && /^\/(?!\/)/.test(route.query.redirect) && !route.query.redirect.startsWith('/access-retry') ? route.query.redirect : '/projects'
  try { await router.replace(path) } finally { retrying.value = false }
}
</script>

<style scoped>
.access-retry { min-height: 100vh; display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 16px; }
</style>
