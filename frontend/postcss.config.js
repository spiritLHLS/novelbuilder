export default {
  plugins: {
    // Lightning CSS does not publish a native s390x build. Keep the
    // Tailwind PostCSS plugin available on that architecture while using
    // its portable fallback instead of failing the production build.
    '@tailwindcss/postcss': {
      optimize: process.arch !== 's390x',
    },
    autoprefixer: {},
  },
}
