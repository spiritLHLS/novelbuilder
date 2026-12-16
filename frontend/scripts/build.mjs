import { build } from 'vite'

// Tailwind's WASI scanner on s390x keeps a MessagePort open even after
// Rollup has closed the bundle. Only terminate this one-shot CLI, after all
// writes and close hooks have settled. Never fingerprint a failed build.
try {
  await build()
} catch (error) {
  if (process.arch !== 's390x') throw error
  console.error(error)
  process.exitCode = 1
}
if (process.arch === 's390x') process.exit(process.exitCode ?? 0)
