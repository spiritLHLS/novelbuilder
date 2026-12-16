<template>
  <div class="login-page">
    <div class="login-card">
      <div class="login-logo">
        <span class="logo-icon"><el-icon><Lock /></el-icon></span>
        <div class="login-logo-text">
          <h1>安全工作区</h1>
          <p>受保护的访问入口</p>
        </div>
      </div>

      <el-form
        ref="formRef"
        :model="form"
        :rules="rules"
        label-position="top"
        class="login-form"
        @submit.prevent="handleLogin"
      >
        <el-form-item label="用户名" prop="username">
          <el-input
            v-model="form.username"
            placeholder="请输入用户名"
            size="large"
            :prefix-icon="User"
            autocomplete="username"
          />
        </el-form-item>

        <el-form-item label="密码" prop="password">
          <el-input
            v-model="form.password"
            type="password"
            placeholder="请输入密码"
            size="large"
            :prefix-icon="Lock"
            show-password
            autocomplete="current-password"
          />
        </el-form-item>

        <el-alert
          v-if="errorMsg"
          :title="errorMsg"
          type="error"
          :closable="false"
          style="margin-bottom: 16px"
        />

        <el-button
          type="primary"
          size="large"
          :loading="loading"
          style="width: 100%"
          native-type="submit"
        >
          登 录
        </el-button>
      </el-form>
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, reactive } from 'vue'
import { useRouter } from 'vue-router'
import { ElMessage } from 'element-plus'
import { User, Lock } from '@element-plus/icons-vue'
import type { FormInstance, FormRules } from 'element-plus'
import { useAuthStore } from '@/stores/auth'

const router = useRouter()
const auth = useAuthStore()

const formRef = ref<FormInstance>()
const loading = ref(false)
const errorMsg = ref('')

const form = reactive({ username: '', password: '' })

const rules: FormRules = {
  username: [{ required: true, message: '请输入用户名', trigger: 'blur' }],
  password: [{ required: true, message: '请输入密码', trigger: 'blur' }],
}

async function handleLogin() {
  if (!formRef.value || loading.value) return
  loading.value = true
  errorMsg.value = ''
  try {
    const valid = await formRef.value.validate().catch(() => false)
    if (!valid) return
    await auth.login(form.username, form.password)
    ElMessage.success('登录成功')
    // Navigate to the originally-requested route or the project list.
    // Only allow relative (same-origin) paths to prevent open redirect attacks.
    const redirectParam = router.currentRoute.value.query.redirect
    const redirect =
      typeof redirectParam === 'string' && /^\/(?![\/\\])/.test(redirectParam)
        ? redirectParam
        : '/projects'
    await router.replace(redirect)
  } catch (e: any) {
    // Keep the public login surface deliberately generic. Detailed provider,
    // deployment and routing diagnostics belong behind an authenticated page.
    errorMsg.value = '登录失败，请检查凭据或稍后重试'
  } finally {
    loading.value = false
  }
}
</script>

<style scoped>
.login-page {
  min-height: 100vh;
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 20px;
  background: var(--nb-workspace-bg);
}

.login-card {
  width: min(390px, 100%);
  background: var(--nb-card-bg);
  border: 1px solid var(--nb-border-strong);
  border-radius: 2px;
  padding: 28px 30px;
  box-shadow: none;
}

.login-logo {
  display: flex;
  align-items: center;
  gap: 10px;
  margin-bottom: 22px;
  padding-bottom: 16px;
  border-bottom: 1px solid var(--nb-divider);
}

.logo-icon {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 34px;
  height: 34px;
  border-radius: 2px;
  background: var(--nb-accent);
  color: #fff;
  font-size: 19px;
}

.login-logo-text h1 {
  font-size: 18px;
  font-weight: 650;
  color: var(--nb-text-primary);
  line-height: 1.2;
}

.login-logo-text p {
  font-size: 12px;
  color: var(--nb-text-muted);
  margin-top: 2px;
}

.login-form :deep(.el-form-item__label) {
  font-weight: 500;
}
</style>
