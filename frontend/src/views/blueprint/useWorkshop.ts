import { computed, onBeforeUnmount, onMounted, ref, shallowRef, watch } from 'vue'
import { onBeforeRouteLeave, onBeforeRouteUpdate, useRouter } from 'vue-router'
import { ElMessage, ElMessageBox } from 'element-plus'
import { getApiErrorMessage, getApiErrorStatus, taskApi } from '@/api'
import {
  takeIdea, workshopApi,
  type Workshop, type WorkshopDraft, type WorkshopRequest, type WorkshopRound, type VolumePlan,
} from '@/api/workshop'

export const planFields = [
  { key: 'opening', label: '开局处境', limit: 500, placeholder: '从哪一个未解决的处境开始？谁知道什么，手里还剩什么？' },
  { key: 'mission', label: '目标与阻力', limit: 500, placeholder: '主角必须争取什么？谁有充分的理由阻止，失败会失去什么？' },
  { key: 'turns', label: '关键转折', limit: 1500, placeholder: '写下两三次重要选择，以及每次选择如何改变下一次行动。' },
  { key: 'payoff', label: '高潮与兑现', limit: 600, placeholder: '哪个行动回答了本卷的问题？主角付出了什么代价？' },
  { key: 'handoff', label: '卷末状态', limit: 500, placeholder: '人物、关系和资源发生了哪些变化？仍不确定的事可以留白。' },
] as const

const clone = <T>(value: T): T => JSON.parse(JSON.stringify(value))
const blankPlan = (): VolumePlan => ({ title: '', protagonist: '', opening: '', mission: '', turns: '', payoff: '', handoff: '' })
const activeStates = ['pending', 'running', 'paused', 'checking']
export function useWorkshop(projectId: string) {
  const router = useRouter()
  const workspace = shallowRef<Workshop>()
  const scope = computed(() => workspace.value?.scope)
  const draft = ref<WorkshopDraft>({
    chapter_count: 12, constraints: '', prompt: '', final: false, intent: 'explore', selected: [], plan: blankPlan(),
  })
  const loading = ref(true)
  const saving = ref(false)
  const action = ref('')
  const failure = ref('')
  const conflict = ref(false)
  const taskStatus = ref('')
  const taskError = ref('')
  const idea = ref(takeIdea(projectId))
  const lastSaved = ref('')
  const undoDraft = ref<WorkshopDraft>()
  const history = computed(() => workspace.value?.history ?? [])
  const dirty = computed(() => !!workspace.value && JSON.stringify(draft.value) !== lastSaved.value)
  const active = computed(() => activeStates.includes(taskStatus.value))
  const locked = computed(() => loading.value || active.value || !!action.value)
  const contextChanged = computed(() => !!workspace.value?.base_key && workspace.value.base_key !== scope.value?.key)
  const endChapter = computed(() => (scope.value?.chapter_start || 1) + (draft.value.chapter_count || 1) - 1)
  const hasPlan = computed(() => !!draft.value.plan.title.trim() || planFields.some(f => !!draft.value.plan[f.key].trim()))
  const complete = computed(() => !!draft.value.plan.title.trim()
    && (scope.value?.volume_num !== 1 || !!draft.value.plan.protagonist.trim() || !!scope.value.protagonist)
    && planFields.every(f => draft.value.plan[f.key].trim()) && !!draft.value.chapter_count)
  const selectedOptions = computed(() => history.value.flatMap(r => r.options || []).filter(o => draft.value.selected.includes(o.id)))
  let disposed = false
  let saveTimer: number | undefined
  let pollTimer: number | undefined
  let generation = 0
  let savingRequest: Promise<boolean> | undefined

  function update(data: Workshop) {
    workspace.value = data
    draft.value = clone(data.draft)
    lastSaved.value = JSON.stringify(draft.value)
    failure.value = ''
    conflict.value = false
  }

  function request(): WorkshopRequest {
    const w = workspace.value!
    return { revision: w.revision, scope_key: w.scope.key, draft: clone(draft.value) }
  }

  function remember() { undoDraft.value = clone(draft.value) }

  function restore(value: WorkshopDraft) {
    remember()
    draft.value = clone(value)
    const valid = new Set(history.value.filter(r => r.volume_num === scope.value?.volume_num).flatMap(r => r.options?.map(o => o.id) ?? []))
    draft.value.selected = draft.value.selected.filter(id => valid.has(id))
    if (scope.value?.protagonist || scope.value?.volume_num !== 1) draft.value.plan.protagonist = scope.value?.protagonist || ''
  }

  function replacePlan(plan = blankPlan()) {
    remember()
    draft.value.plan = clone(plan)
    if (scope.value?.protagonist || scope.value?.volume_num !== 1) draft.value.plan.protagonist = scope.value?.protagonist || ''
  }

  function handleError(error: unknown) {
    failure.value = getApiErrorMessage(error, '操作未完成，请稍后重试。')
    conflict.value = getApiErrorStatus(error) === 409
  }

  function queueSave() {
    window.clearTimeout(saveTimer)
    if (disposed || !dirty.value || locked.value || conflict.value || contextChanged.value || !draft.value.chapter_count) return
    saveTimer = window.setTimeout(() => void save(), 950)
  }
  watch(draft, queueSave, { deep: true })

  // A later keystroke must survive an earlier autosave response. Serialize all
  // writes to use the server revision returned by the preceding request.
  async function save(): Promise<boolean> {
    window.clearTimeout(saveTimer)
    while (savingRequest) {
      if (!await savingRequest) return false
      if (!dirty.value) return true
    }
    if (!dirty.value || disposed) return true
    if (conflict.value || contextChanged.value || active.value || !draft.value.chapter_count) return false
    saving.value = true
    const body = request()
    const serialized = JSON.stringify(body.draft)
    savingRequest = workshopApi.save(projectId, body).then(({ data }) => {
      if (disposed) return true
      workspace.value = data.data
      // Preserve whitespace, cursor position and any newer edits in the editor.
      lastSaved.value = serialized
      failure.value = ''
      if (dirty.value) queueSave()
      return true
    }).catch(error => {
      if (!disposed) handleError(error)
      return false
    }).finally(() => { savingRequest = undefined; saving.value = false })
    return savingRequest
  }

  function stopPolling() {
    generation++
    window.clearTimeout(pollTimer)
  }

  async function watchTask(first = false) {
    const id = workspace.value?.task_id
    if (disposed || !id) return
    stopPolling()
    const token = generation
    const stale = () => disposed || generation !== token || id !== workspace.value?.task_id
    const again = (delay: number) => { pollTimer = window.setTimeout(() => void watchTask(), delay) }
    if (!taskStatus.value) taskStatus.value = 'checking'
    try {
      const { data: { data: task } } = await taskApi.get(id)
      if (stale()) return
      taskError.value = ''
      if (activeStates.includes(task.status)) {
        taskStatus.value = task.status
        again(document.hidden || task.status === 'paused' ? 7000 : 2400)
        return
      }
      if (!first || (task.status === 'done' && workspace.value!.revision === task.payload?.revision)) {
        const latest = await workshopApi.get(projectId)
        if (stale()) return
        update(latest.data.data)
        if (workspace.value?.task_id && workspace.value.task_id !== id) {
          taskStatus.value = ''
          void watchTask(true)
          return
        }
      }
      taskStatus.value = task.status
      if (task.status === 'failed') taskError.value = task.error_message || '本轮未完成，手稿与问题已保留。'
    } catch (e) {
      if (stale()) return
      if (getApiErrorStatus(e) === 404) {
        taskStatus.value = ''
        taskError.value = '任务记录已清理。手稿仍保存在项目中。'
        return
      }
      taskError.value = '正在重新连接任务队列，已发出的讨论无需重复提交。'
      again(5500)
    }
  }

  async function load() {
    if (disposed) return
    stopPolling()
    loading.value = true
    try {
      const { data } = await workshopApi.get(projectId)
      if (disposed) return
      update(data.data)
      taskStatus.value = ''
      taskError.value = ''
      undoDraft.value = undefined
      if (workspace.value?.task_id) void watchTask(true)
      if (idea.value && !data.data.revision && idea.value.length <= 4000) {
        draft.value.prompt = idea.value
        idea.value = ''
      }
    } catch (e) {
      if (!disposed) handleError(e)
    } finally {
      loading.value = false
      if (dirty.value) queueSave()
    }
  }

  async function refresh(keepDraft: boolean) {
    if (locked.value || saving.value) return
    const previous = workspace.value
    const local = clone(draft.value)
    if (keepDraft || dirty.value) {
      try {
        await ElMessageBox.confirm(keepDraft
          ? '重新读取项目和讨论历史，将本页手稿留在编辑器里供你核对。你确认前不会覆盖服务器上的手稿。'
          : '用服务器上的最新版本替换本页内容？未保存的修改将丢失。', '重新读取构思', { type: 'warning' })
      } catch { return }
    }
    if (disposed) return
    await load()
    if (keepDraft && previous !== workspace.value) {
      if (active.value) {
        undoDraft.value = local
        ElMessage.info('讨论尚未结束。可在任务结束后使用“撤回替换”找回原手稿。')
      } else {
        restore(local)
        conflict.value = true
        failure.value = '已读取最新项目。本页保留了原手稿，确认后才会写入当前卷。'
      }
    }
  }

  async function confirmCurrentDraft() {
    if (locked.value) return
    try {
      await ElMessageBox.confirm(`确认将编辑器中的内容作为第 ${scope.value?.volume_num} 卷的构思草稿？只保存手稿，不会修改正式蓝图。`, '确认当前范围')
    } catch { return }
    const data = workspace.value!
    const valid = new Set(history.value.filter(r => r.volume_num === data.scope.volume_num).flatMap(r => r.options?.map(o => o.id) || []))
    draft.value.selected = draft.value.selected.filter(id => valid.has(id))
    if (data.scope.protagonist || data.scope.volume_num !== 1) draft.value.plan.protagonist = data.scope.protagonist || ''
    workspace.value = { ...data, base_key: data.scope.key }
    conflict.value = false
    failure.value = ''
    lastSaved.value = ''
    await save()
  }

  async function submit(kind: 'discuss' | 'checkpoint' | 'remove' | 'publish', round?: WorkshopRound) {
    if (locked.value || !workspace.value || conflict.value || contextChanged.value) return
    if (kind === 'remove') {
      try {
        await ElMessageBox.confirm('移除这条构思历史及其候选方向？已放入手稿的文字、正式蓝图和正文均会保留。', '移除历史', { type: 'warning' })
      } catch { return }
    }
    if (disposed || locked.value) return
    action.value = kind
    window.clearTimeout(saveTimer)
    try {
      if (savingRequest && !await savingRequest) return
      if (disposed || conflict.value || contextChanged.value) return
      const body = request()
      if (kind === 'publish') {
        const { data } = await workshopApi.publish(projectId, body)
        if (disposed) return
        lastSaved.value = JSON.stringify(draft.value)
        ElMessage.success(`第 ${data.data.volume_num} 卷已写入蓝图草稿，请审核后再开写。`)
        await router.push(`/projects/${projectId}/blueprint`)
        if (!disposed) await load()
        return
      }
      const { data } = kind === 'discuss'
        ? await workshopApi.discuss(projectId, body)
        : await workshopApi.save(projectId, { ...body, checkpoint: kind === 'checkpoint', remove_round: round?.id })
      if (disposed) return
      update(data.data)
      taskStatus.value = ''
      taskError.value = ''
      if (kind === 'discuss') void watchTask()
      if (kind === 'checkpoint') ElMessage.success('已保存手稿版本，可从历史中恢复。')
    } catch (e) {
      if (!disposed) handleError(e)
    } finally {
      action.value = ''
    }
  }

  async function controlTask(kind: 'cancel' | 'resume' | 'pause') {
    const id = workspace.value?.task_id
    if (!id || action.value) return
    action.value = kind
    stopPolling()
    try {
      await taskApi[kind](id)
    } catch (e) {
      if (!disposed) ElMessage.warning(getApiErrorMessage(e))
    } finally {
      action.value = ''
      if (!disposed) void watchTask()
    }
  }

  function beforeUnload(e: BeforeUnloadEvent) {
    if (dirty.value || saving.value) {
      e.preventDefault()
      e.returnValue = ''
    }
  }

  async function beforeLeave() {
    if (action.value && dirty.value) return false
    if (!dirty.value || await save() && !dirty.value) return true
    try {
      await ElMessageBox.confirm('本页仍有未保存的修改，离开将丢失这些修改。', '离开互动构思', {
        confirmButtonText: '放弃修改并离开', cancelButtonText: '留在本页', type: 'warning',
      })
      return true
    } catch { return false }
  }
  onBeforeRouteLeave(beforeLeave)
  onBeforeRouteUpdate((to, from) => to.params.projectId !== from.params.projectId ? beforeLeave() : true)
  onMounted(() => {
    window.addEventListener('beforeunload', beforeUnload)
    void load()
  })
  onBeforeUnmount(() => {
    disposed = true
    window.clearTimeout(saveTimer)
    stopPolling()
    window.removeEventListener('beforeunload', beforeUnload)
  })
  return {
    workspace, scope, history, draft, dirty, saving, loading, locked, failure, conflict, action, active,
    complete, hasPlan, endChapter, selectedOptions, taskStatus, taskError, undoDraft, idea, contextChanged,
    load, refresh, save, submit, controlTask, restore, remember, replacePlan, confirmCurrentDraft,
  }
}
