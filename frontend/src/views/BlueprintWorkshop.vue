<template>
  <main class="workshop" :aria-busy="loading">
    <header class="top row">
      <div>
        <h1>互动构思</h1>
        <p class="muted">先想清一卷，就能开始写。后面的故事可以边写边定。</p>
      </div>
      <div class="row tools">
        <span v-if="workspace" class="save-state" role="status">
          {{ saving ? '正在保存…' : dirty ? '有未保存的修改' : workspace.revision ? '已保存在项目中' : '自动保存草稿' }}
        </span>
        <el-button v-if="workspace" :disabled="locked || saving" @click="refresh(false)">刷新</el-button>
        <el-button plain @click="go('blueprint')">蓝图管理 <el-icon><ArrowRight /></el-icon></el-button>
      </div>
    </header>

    <el-skeleton v-if="loading" :rows="8" animated />
    <div v-else-if="!workspace || !scope" class="panel">
      <p role="alert">{{ failure || '无法读取构思。' }}</p>
      <el-button @click="load">重新加载</el-button>
    </div>
    <template v-else>
      <section class="range row">
        <div>
          <div class="row range-title">
            <span class="book">{{ scope.title }}</span>
            <strong>第 {{ scope.volume_num }} 卷</strong>
            <span>第 {{ scope.chapter_start }}–{{ endChapter }} 章</span>
          </div>
          <p class="muted">
            <template v-if="scope.previous_title">承接《{{ scope.previous_title }}》 · </template>
            {{ scope.latest_chapter ? '正文已到第 ' + scope.latest_chapter + ' 章' : '尚无项目正文' }}
            <template v-if="scope.reference_count"> · 已完成分析的参考书 {{ scope.reference_count }} 部</template>
          </p>
        </div>
        <div class="row tools">
          <label for="chapter-count">本卷章数</label>
          <el-input-number id="chapter-count" v-model="draft.chapter_count" controls-position="right" :precision="0"
            :min="1" :max="1000" :disabled="locked" />
          <el-checkbox v-model="draft.final" :disabled="locked">这是终卷</el-checkbox>
        </div>
      </section>

      <div v-if="scope.blocker" role="status" class="notice row">
        <span>{{ scope.blocker }} 可以继续整理手稿。</span>
        <el-button link type="primary" @click="go('blueprint')">查看蓝图</el-button>
      </div>
      <div v-if="failure || contextChanged" class="notice warn" role="alert">
        <p>{{ failure || '手稿保存后，项目设定、蓝图或章节发生了变化。请核对当前卷号和前文，再继续使用这份手稿。' }}</p>
        <div class="row tools">
          <el-button v-if="conflict" plain :disabled="locked || saving" @click="refresh(true)">读取最新项目并保留本页手稿</el-button>
          <el-button v-if="contextChanged || conflict" type="warning" plain :disabled="locked || saving" @click="confirmCurrentDraft">确认使用本页手稿</el-button>
          <el-button v-else-if="dirty" :disabled="locked || saving" @click="save">重试保存</el-button>
          <el-button v-if="failure" :disabled="locked" @click="downloadDraft">下载本页手稿</el-button>
        </div>
      </div>
      <div class="columns">
        <div class="discussion">
          <section class="panel compose">
            <div class="row section-title">
              <h2>和策划讨论</h2>
              <el-button link type="primary" @click="focusPlan">直接手写卷纲 <el-icon><EditPen /></el-icon></el-button>
            </div>
            <nav aria-label="讨论方式" class="modes">
              <button v-for="mode in modes" :key="mode.id" type="button" :aria-pressed="draft.intent === mode.id"
                :disabled="locked" @click="draft.intent = mode.id">
                <el-icon><component :is="mode.icon" /></el-icon>{{ mode.label }}
              </button>
            </nav>
            <p class="muted">{{ chosen.hint }}</p>
            <label class="field">固定要求 <span>每轮保留，只有写入手稿的内容会进入蓝图</span>
              <el-input v-model="draft.constraints" type="textarea" :disabled="locked" :maxlength="2000" :autosize="{ minRows: 2, maxRows: 7 }"
                placeholder="例如，主角不能靠预知破局，故事发生在同一个夜晚。" />
            </label>
            <div v-if="selectedOptions.length" class="selection row">
              <span>本轮带入</span>
              <el-tag v-for="option in selectedOptions" :key="option.id" :closable="!locked" :title="option.pitch"
                @close="toggle(option.id)">{{ option.plan.title }}</el-tag>
            </div>
            <div v-if="idea" class="notice">
              <p class="clamp">来自工作台的想法 · {{ idea }}</p>
              <el-button link type="primary" :disabled="locked" @click="insertIdea">加入本轮</el-button>
              <el-button link @click="idea = ''">忽略</el-button>
            </div>
            <label class="field">本轮想法
              <el-input ref="promptInput" v-model="draft.prompt" type="textarea" :disabled="locked" :maxlength="4000"
                show-word-limit :autosize="{ minRows: 4, maxRows: 12 }" :placeholder="chosen.placeholder" />
            </label>
            <div v-if="active" class="notice row" role="status">
              <span><el-icon v-if="taskStatus !== 'paused'" class="is-loading"><Loading /></el-icon>
                {{ taskText }}，可切换页面后回来查看。</span>
              <div class="row tools">
                <el-button v-if="taskStatus === 'paused'" :disabled="!!action" @click="controlTask('resume')">继续</el-button>
                <el-button v-else :disabled="!!action" @click="controlTask('pause')">暂停</el-button>
                <el-button type="danger" plain :disabled="!!action" @click="controlTask('cancel')">取消本轮</el-button>
              </div>
            </div>
            <div v-else class="row send">
              <span class="muted">只讨论，不会自动改稿或生成正文。</span>
              <el-button type="primary" :loading="action === 'discuss'" :disabled="blocked || !canDiscuss"
                @click="submit('discuss')">{{ chosen.action }} <el-icon><Promotion /></el-icon></el-button>
            </div>
            <p v-if="scope.project_status === 'paused'" class="muted">项目已暂停，可先编辑，恢复项目后继续讨论。</p>
            <p v-if="taskError" class="error" role="alert">{{ taskError }}</p>
            <p v-else-if="taskStatus === 'cancelled'" class="muted">本轮已取消。问题和手稿均保留。</p>
          </section>

          <div class="row history-title">
            <h2>讨论与版本</h2>
            <span class="muted">项目保留最近 20 条</span>
          </div>
          <section v-if="!history.length" class="panel empty">
            <el-icon><ChatLineRound /></el-icon>
            <h3>从一个还没想通的问题开始</h3>
            <p>比如“我只想好了卷末的背叛，怎样写才能让两个人都情有可原？”</p>
            <p>结果会放在这里。你可以比较、组合，或只取其中一个转折。</p>
          </section>

          <details v-for="(round, i) in history" :key="round.id" :open="i === 0 && round.volume_num === scope.volume_num"
            class="panel round">
            <summary>
              <span class="type">{{ kindLabel[round.kind] }} · 第 {{ round.volume_num }} 卷</span>
              <time>{{ formatTime(round.created_at) }}</time>
              <strong>{{ round.kind === 'discussion' ? round.draft.prompt || round.reply || '继续讨论' : round.draft.plan.title || '未命名手稿' }}</strong>
            </summary>
            <div class="round-body">
              <p v-if="round.kind === 'discussion' && round.draft.prompt" class="speech">{{ round.draft.prompt }}</p>
              <p v-if="round.reply" class="prose">{{ round.reply }}</p>
              <article v-for="(option, pos) in round.options || []" :key="option.id" class="option" :class="{ selected: draft.selected.includes(option.id) }">
                <div class="row section-title">
                  <h3><span class="number">{{ String.fromCharCode(65 + pos) }}</span>{{ option.plan.title }}</h3>
                  <el-checkbox v-if="round.volume_num === scope.volume_num" :model-value="draft.selected.includes(option.id)"
                    :disabled="locked || (!draft.selected.includes(option.id) && draft.selected.length >= 3)"
                    @change="toggle(option.id)">带入下轮</el-checkbox>
                </div>
                <p class="prose">{{ option.pitch || option.plan.mission }}</p>
                <p v-if="option.tradeoff" class="tradeoff">取舍 · {{ option.tradeoff }}</p>
                <details class="option-plan">
                  <summary>查看卷纲{{ round.volume_num === scope.volume_num ? '，按段取用' : '' }}</summary>
                  <p v-if="option.plan.protagonist">主角 · {{ option.plan.protagonist }}</p>
                  <div v-for="field in planFields" :key="field.key" class="fragment">
                    <div class="row section-title">
                      <b>{{ field.label }}</b>
                      <el-button v-if="round.volume_num === scope.volume_num && option.plan[field.key]"
                        link type="primary" :disabled="locked" @click="adoptPart(field.key, option.plan[field.key])">取用这段</el-button>
                    </div>
                    <p class="prose">{{ option.plan[field.key] || '留待讨论' }}</p>
                  </div>
                </details>
                <div v-if="round.volume_num === scope.volume_num" class="row tools">
                  <el-button size="small" :disabled="locked" @click="follow(option.id)">沿此方向推演</el-button>
                  <el-button size="small" type="primary" plain :disabled="locked" @click="adopt(option.plan)">放入手稿</el-button>
                </div>
              </article>
              <div v-if="round.question" class="question">
                <b>接下来</b>
                <p class="prose">{{ round.question }}</p>
                <el-button v-if="round.volume_num === scope.volume_num" link type="primary" :disabled="locked" @click="answer(round.question)">回答这个问题</el-button>
              </div>
              <details class="option-plan">
                <summary>{{ round.kind === 'published' ? '提交时的卷纲' : '当时的手稿' }} · {{ round.draft.chapter_count }} 章</summary>
                <p v-if="round.draft.constraints" class="prose">固定要求 · {{ round.draft.constraints }}</p>
                <p class="prose">{{ round.draft.plan.title }} {{ round.draft.plan.protagonist }}</p>
                <p v-for="field in planFields" :key="field.key" class="prose">{{ field.label }} · {{ round.draft.plan[field.key] || '未填写' }}</p>
              </details>
              <div class="row tools">
                <el-button v-if="round.volume_num === scope.volume_num && round.kind !== 'published'" link type="primary"
                  :disabled="locked" @click="restoreRound(round)">恢复当时的手稿</el-button>
                <el-button link type="danger" :disabled="blocked" @click="submit('remove', round)">移除历史</el-button>
              </div>
            </div>
          </details>
        </div>

        <section ref="planPanel" class="panel manuscript" tabindex="-1">
          <div class="row section-title">
            <h2>第 {{ scope.volume_num }} 卷手稿</h2>
            <div class="row tools">
              <el-button v-if="undoDraft" link :disabled="locked" @click="restore(undoDraft)">撤回替换</el-button>
              <el-button plain :disabled="blocked || (!hasPlan && !draft.prompt && !draft.constraints)" @click="submit('checkpoint')">存为版本</el-button>
            </div>
          </div>
          <p class="muted">可以直接填写，也可以从讨论中取用。不会改写已规划的卷。</p>
          <label class="field">卷名
            <el-input v-model="draft.plan.title" :disabled="locked" :maxlength="120" placeholder="给这一卷取个名字" />
          </label>
          <label v-if="scope.protagonist || scope.volume_num === 1" class="field">主角
            <span>{{ scope.protagonist ? '沿用已有角色' : '确认首卷时将创建主角档案' }}</span>
            <el-input v-if="scope.protagonist" :model-value="scope.protagonist" disabled />
            <el-input v-else v-model="draft.plan.protagonist" :disabled="locked" :maxlength="100" placeholder="只填人物姓名" />
          </label>
          <label v-for="field in planFields" :key="field.key" class="field">{{ field.label }}
            <el-input v-model="draft.plan[field.key]" type="textarea" :disabled="locked" :maxlength="field.limit"
              :autosize="{ minRows: field.key === 'turns' ? 4 : 2, maxRows: 12 }" :placeholder="field.placeholder" />
          </label>
          <p v-if="scope.plan_mode === 'serial_final'" class="notice warn">前卷曾设为终卷。追加后会重新打开规划，请核对原结局与本卷开局。</p>
          <div class="row send">
            <el-button :disabled="locked || !hasPlan" text @click="clearPlan">清空手稿</el-button>
            <el-button type="primary" :disabled="blocked || !complete || !!scope.blocker" @click="preview = true">
              核对并{{ scope.volume_num === 1 ? '创建首卷' : '追加本卷' }}
            </el-button>
          </div>
          <p class="muted" v-if="!complete">补齐手稿各项即可提交，无需先生成全书大纲。</p>
        </section>
      </div>

      <el-dialog v-model="preview" title="核对本卷蓝图" width="min(92vw, 640px)" :close-on-click-modal="false"
        :show-close="!action" :close-on-press-escape="!action" append-to-body>
        <div class="preview">
          <h3>第 {{ scope.volume_num }} 卷《{{ draft.plan.title }}》</h3>
          <p>第 {{ scope.chapter_start }}–{{ endChapter }} 章 · {{ draft.final ? '全书终卷' : '后续卷保持开放' }}</p>
          <p v-if="scope.protagonist || draft.plan.protagonist">{{ scope.protagonist ? '沿用主角' : '新建主角' }} · {{ scope.protagonist || draft.plan.protagonist }}</p>
          <p v-for="field in planFields" :key="field.key" class="prose"><b>{{ field.label }}</b>　{{ draft.plan[field.key] }}</p>
        </div>
        <el-alert type="info" show-icon :closable="false" title="只写入上面的卷纲。蓝图将转为草稿，审核通过后可生成本卷细纲。前卷、正文和既有章纲不会被覆盖。" />
        <template #footer>
          <el-button :disabled="!!action" @click="preview = false">继续编辑</el-button>
          <el-button type="primary" :disabled="blocked || !complete" :loading="action === 'publish'" @click="publish">确认写入蓝图</el-button>
        </template>
      </el-dialog>
    </template>
  </main>
</template>

<script setup lang="ts">
import { computed, nextTick, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { ElMessage, ElMessageBox } from 'element-plus'
import type { VolumePlan, WorkshopRound } from '@/api/workshop'
import { planFields, useWorkshop } from './blueprint/useWorkshop'

const projectId = String(useRoute().params.projectId)
const router = useRouter()
const {
  workspace, scope, history, draft, dirty, saving, loading, locked, failure, conflict, action, active,
  complete, hasPlan, endChapter, selectedOptions, taskStatus, taskError, undoDraft, idea, contextChanged,
  load, refresh, save, submit, controlTask, restore, remember, replacePlan, confirmCurrentDraft,
} = useWorkshop(projectId)

const modes = [
  { id: 'explore', icon: 'MagicStick', label: '发散', action: '比较方向',
    hint: '从一个片段出发，比较三种有不同后果的选择。', placeholder: '可以只有一句话、一个结局，或一处还没想清楚的矛盾。' },
  { id: 'develop', icon: 'ChatLineRound', label: '推演', action: '继续推演',
    hint: '带上手稿和选中的方向，追问动机、证据或代价。', placeholder: '例如，保留 A 的开局，用 B 中的误判作转折，怎样让配角主动介入？' },
  { id: 'converge', icon: 'DocumentChecked', label: '收束', action: '整理一份卷纲',
    hint: '将相容的选择整理成一份卷纲，确认后再放入手稿。', placeholder: '哪些必须留下？哪些不接受？也可以直接整理已有手稿。' },
] as const
const chosen = computed(() => modes.find(m => m.id === draft.value.intent) ?? modes[0])
const kindLabel = { discussion: '讨论', checkpoint: '手稿版本', published: '已写入蓝图' }
const taskText = computed(() => ({ running: '策划正在回应', paused: '讨论已暂停', pending: '已加入任务队列' } as Record<string,string>)[taskStatus.value] ?? '正在同步本轮进度')
const blocked = computed(() => locked.value || conflict.value || contextChanged.value || !draft.value.chapter_count)
const canDiscuss = computed(() => scope.value?.project_status !== 'paused' &&
  !!(draft.value.prompt.trim() || draft.value.constraints.trim() || hasPlan.value || draft.value.selected.length || scope.value?.latest_chapter))
const preview = ref(false)
const promptInput = ref<{ focus: () => void }>()
const planPanel = ref<HTMLElement>()

function go(page: string) { void router.push(`/projects/${projectId}/${page}`) }
function formatTime(value: string) {
  return new Date(value).toLocaleString('zh-CN', { month: 'numeric', day: 'numeric', hour: '2-digit', minute: '2-digit' })
}
function focusPlan() {
  planPanel.value?.scrollIntoView({ block: 'start', behavior: 'smooth' })
  planPanel.value?.focus({ preventScroll: true })
}
function focusPrompt() { void nextTick(() => promptInput.value?.focus()) }
function toggle(id: string) {
  const selected = draft.value.selected
  if (selected.includes(id)) draft.value.selected = selected.filter(v => v !== id)
  else if (selected.length < 3) selected.push(id)
}
function follow(id: string) {
  draft.value.selected = [id]
  draft.value.intent = 'develop'
  focusPrompt()
}
function addToPrompt(text: string) {
  const value = [draft.value.prompt.trim(), text].filter(Boolean).join('\n')
  if (value.length > 4000) {
    ElMessage.warning('合并后的本轮输入超过 4000 字，请先缩短内容。')
    return false
  }
  draft.value.prompt = value
  focusPrompt()
  return true
}
function insertIdea() { if (addToPrompt(idea.value)) idea.value = '' }
function answer(question: string) {
  if (addToPrompt('关于“' + question + '”，我的想法是')) draft.value.intent = 'develop'
}
function adoptPart(key: keyof VolumePlan, value: string) {
  remember()
  draft.value.plan[key] = value
  ElMessage.success('已取用这一段，手稿中可以撤回。')
}
async function adopt(plan: VolumePlan) {
  if (hasPlan.value || draft.value.plan.protagonist) {
    try {
      await ElMessageBox.confirm('用这份方案替换当前卷纲手稿？固定要求和讨论历史会保留。', '放入手稿')
    } catch { return }
  }
  replacePlan(plan)
  focusPlan()
}
async function restoreRound(round: WorkshopRound) {
  try {
    await ElMessageBox.confirm('将恢复当时的章数、固定要求、问题和手稿。后来的讨论仍会保留。', '恢复手稿')
  } catch { return }
  restore(round.draft)
  focusPlan()
}
async function clearPlan() {
  try {
    await ElMessageBox.confirm('清空这一卷的手稿？已保存的版本、固定要求与正式蓝图不会改动。', '清空手稿', { type: 'warning' })
  } catch { return }
  replacePlan()
}
async function publish() {
  await submit('publish')
  preview.value = false
}
function downloadDraft() {
  const blob = new Blob([JSON.stringify(draft.value, null, 2)], { type: 'application/json' })
  const link = document.createElement('a')
  link.href = URL.createObjectURL(blob)
  link.download = `第${scope.value?.volume_num}卷-构思手稿.json`
  link.click()
  window.setTimeout(() => URL.revokeObjectURL(link.href), 1500)
}
</script>

<style scoped src="./blueprint/workshop.css"></style>
