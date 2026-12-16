import { createApp } from 'vue'
import { createPinia } from 'pinia'
import ElementPlus from 'element-plus'
import zhCn from 'element-plus/es/locale/lang/zh-cn'
import 'element-plus/dist/index.css'
import 'element-plus/theme-chalk/dark/css-vars.css'
import * as ElementPlusIconsVue from '@element-plus/icons-vue'
import { BarChart, LineChart, RadarChart, ScatterChart } from 'echarts/charts'
import {
  DataZoomComponent,
  GridComponent,
  LegendComponent,
  RadarComponent,
  TooltipComponent,
} from 'echarts/components'
import { use } from 'echarts/core'
import { CanvasRenderer } from 'echarts/renderers'
import './assets/main.css'

import App from './App.vue'
import router from './router'
import PagedTable from './components/PagedTable.vue'
import TablePagination from './components/TablePagination.vue'
import { installDSHEmbed } from './utils/dshEmbed'

installDSHEmbed()

use([
  CanvasRenderer,
  BarChart,
  LineChart,
  RadarChart,
  ScatterChart,
  DataZoomComponent,
  GridComponent,
  LegendComponent,
  RadarComponent,
  TooltipComponent,
])

const app = createApp(App)

app.use(createPinia())
app.use(router)
app.use(ElementPlus, { locale: zhCn })
app.component('PagedTable', PagedTable)
app.component('TablePagination', TablePagination)

for (const [key, component] of Object.entries(ElementPlusIconsVue)) {
  app.component(key, component)
}

// Initial navigation includes asynchronous session verification and lazy public
// views. Mount only after it resolves, so the router's empty start location can
// never paint the workspace before an anonymous visitor reaches the login page.
void router.isReady().then(() => app.mount('#app'))
