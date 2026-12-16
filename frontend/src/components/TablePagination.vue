<template>
  <div class="table-pagination" :class="{ 'table-pagination--compact': compact }">
    <el-pagination
      v-model:current-page="currentPage"
      v-model:page-size="currentPageSize"
      :page-sizes="normalizedPageSizes"
      :total="Math.max(0, total)"
      :layout="layout"
      :size="small ? 'small' : 'default'"
      :background="background"
      :hide-on-single-page="hideOnSinglePage"
      @current-change="emit('current-change', $event)"
      @size-change="emit('size-change', $event)"
    />
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'

const DEFAULT_PAGE_SIZES = [10, 20, 50, 100]

const props = withDefaults(defineProps<{
  page: number
  pageSize: number
  total: number
  pageSizes?: number[]
  layout?: string
  small?: boolean
  background?: boolean
  hideOnSinglePage?: boolean
  compact?: boolean
}>(), {
  pageSizes: () => [10, 20, 50, 100],
  layout: 'total, sizes, prev, pager, next, jumper',
  small: false,
  background: false,
  hideOnSinglePage: false,
  compact: false,
})

const emit = defineEmits<{
  'update:page': [value: number]
  'update:pageSize': [value: number]
  'current-change': [value: number]
  'size-change': [value: number]
}>()

const normalizedPageSizes = computed(() => {
  const values = props.pageSizes
    .map(value => Number(value))
    .filter(value => Number.isInteger(value) && value > 0 && value <= 100)
  const unique = [...new Set(values)]
  return (unique.length ? unique : DEFAULT_PAGE_SIZES).sort((a, b) => a - b)
})

const currentPage = computed({
  get: () => Math.max(1, Number(props.page) || 1),
  set: value => emit('update:page', Math.max(1, Number(value) || 1)),
})

const currentPageSize = computed({
  get: () => {
    const requested = Number(props.pageSize) || 10
    return normalizedPageSizes.value.includes(requested) ? requested : 10
  },
  set: value => {
    const normalized = Number(value)
    emit('update:pageSize', normalizedPageSizes.value.includes(normalized) ? normalized : 10)
  },
})
</script>

<style scoped>
.table-pagination {
  display: flex;
  min-width: 0;
  margin-top: 12px;
  overflow-x: auto;
}

.table-pagination :deep(.el-pagination) {
  margin-inline-start: auto;
  max-width: 100%;
  flex-wrap: wrap;
  justify-content: flex-end;
  row-gap: 8px;
}

.table-pagination :deep(.el-pagination > *) {
  flex-shrink: 0;
}

@media (max-width: 760px) {
  .table-pagination :deep(.el-pagination) {
    --el-pagination-item-gap: 8px;
    justify-content: flex-start;
    margin-inline-start: 0;
  }
  .table-pagination :deep(.el-pagination .el-pager) { flex-wrap: wrap; max-width: 100%; }
}

.table-pagination--compact {
  margin-top: 8px;
}
</style>
