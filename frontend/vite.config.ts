import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'
import { resolve } from 'path'

export default defineConfig({
  plugins: [vue(), {
    name: 'preserve-module-startup',
    // Vite rewrites entry tags and drops data attributes. Set this after that
    // rewrite so a CDN cannot defer app startup beyond the iframe load event.
    transformIndexHtml: {
      order: 'post',
      handler: html => html.replace(/<script\b[^>]*>/g, tag =>
        /\btype=["']module["']/.test(tag) && !tag.includes('data-cfasync=')
          ? tag.replace('<script', '<script data-cfasync="false"') : tag),
    },
  }],
  resolve: {
    alias: {
      '@': resolve(__dirname, 'src'),
    },
  },
  server: {
    port: 3000,
    proxy: {
      '/api': {
        target: process.env.VITE_PROXY_TARGET || 'http://localhost:8080',
        changeOrigin: true,
      },
    },
  },
  build: {
    outDir: 'dist',
    sourcemap: false,
    rollupOptions: {
      output: {
        manualChunks(id) {
          if (!id.includes('/node_modules/')) return
          if (/(?:element-plus|@element-plus)\//.test(id)) return 'vendor-element'
          if (/(?:echarts|zrender|vue-echarts)\//.test(id)) return 'vendor-charts'
          if (/(?:cytoscape|cytoscape-fcose|layout-base|cose-base)\//.test(id)) return 'vendor-graph'
        },
      },
    },
  },
})
