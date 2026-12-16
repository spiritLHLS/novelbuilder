<template>
  <div class="paged-table">
    <el-table ref="tableRef" v-bind="$attrs" :data="pagedData">
      <slot />
    </el-table>
    <TablePagination
      v-model:page="page"
      v-model:page-size="pageSize"
      :total="total"
      :page-sizes="pageSizes"
      :layout="paginationLayout"
      :small="paginationSmall"
      :background="paginationBackground"
      :hide-on-single-page="hideOnSinglePage"
      :compact="paginationCompact"
    />
  </div>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import TablePagination from './TablePagination.vue'

defineOptions({ inheritAttrs: false })

const props = withDefaults(defineProps<{
  data?: unknown[]
  pageSizes?: number[]
  paginationLayout?: string
  paginationSmall?: boolean
  paginationBackground?: boolean
  paginationCompact?: boolean
  hideOnSinglePage?: boolean
  resetKey?: string | number
}>(), {
  data: () => [],
  pageSizes: () => [10, 20, 50, 100],
  paginationLayout: 'total, sizes, prev, pager, next, jumper',
  paginationSmall: false,
  paginationBackground: false,
  paginationCompact: false,
  hideOnSinglePage: false,
  resetKey: undefined,
})

const page = ref(1)
const pageSize = ref(10)
const total = computed(() => props.data.length)
const pageCount = computed(() => Math.max(1, Math.ceil(total.value / pageSize.value)))
const pagedData = computed(() => {
  const start = (page.value - 1) * pageSize.value
  return props.data.slice(start, start + pageSize.value)
})

function clampPage() {
  if (page.value > pageCount.value) page.value = pageCount.value
  if (page.value < 1) page.value = 1
}

watch([() => props.data, () => props.resetKey], clampPage, { deep: false })
watch(pageSize, () => {
  page.value = 1
})

const tableRef = ref<any>(null)

// Keep the common Element Plus table methods available to existing callers.
defineExpose({
  tableRef,
  clearSelection: (...args: any[]) => tableRef.value?.clearSelection(...args),
  toggleRowSelection: (...args: any[]) => tableRef.value?.toggleRowSelection(...args),
  getSelectionRows: (...args: any[]) => tableRef.value?.getSelectionRows(...args) ?? [],
  setCurrentRow: (...args: any[]) => tableRef.value?.setCurrentRow(...args),
  clearSort: (...args: any[]) => tableRef.value?.clearSort(...args),
  doLayout: (...args: any[]) => tableRef.value?.doLayout(...args),
})
</script>

<style scoped>
.paged-table {
  width: 100%;
}
</style>
