import { createHash } from 'node:crypto'
import { existsSync, readFileSync, readdirSync, writeFileSync } from 'node:fs'
import { dirname, join, relative, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

// s390x consumes the portable bundle rather than a native Vite build. Refuse
// to silently ship old UI code after a source or dependency change.
const root = resolve(dirname(fileURLToPath(import.meta.url)), '..')
const output = resolve(process.argv[3] || join(root, 'dist'))
const manifest = join(output, 'bundle-fingerprint.json')
const digest = data => createHash('sha256').update(data).digest('hex')
const compare = (a, b) => a < b ? -1 : a > b ? 1 : 0
function walk(directory) {
  return readdirSync(directory, { withFileTypes: true }).sort((a, b) => compare(a.name, b.name)).flatMap(entry => {
    if (entry.name === '.DS_Store' || entry.name.startsWith('._')) return []
    const path = join(directory, entry.name)
    return entry.isDirectory() ? walk(path) : entry.isFile() ? [path] : []
  })
}
const inputs = [
  ...walk(join(root, 'src')),
  ...(existsSync(join(root, 'public')) ? walk(join(root, 'public')) : []),
  ...['index.html', 'package.json', 'package-lock.json', 'vite.config.ts', 'postcss.config.js',
    'tsconfig.json', 'scripts/build.mjs', 'scripts/bundle-fingerprint.mjs'].map(name => join(root, name)),
]
function checksums(files, base) {
  return Object.fromEntries(files.map(path => [relative(base, path).split('\\').join('/'), digest(readFileSync(path))])
    .sort(([a], [b]) => compare(a, b)))
}
const source = digest(JSON.stringify(checksums(inputs, root)))
const assets = checksums(walk(output).filter(path => path !== manifest), output)
if (process.argv[2] === 'write') {
  writeFileSync(manifest, JSON.stringify({ version: 1, source, assets }, null, 2) + '\n')
  console.log('Portable frontend bundle fingerprint written')
} else if (process.argv[2] === 'verify') {
  const saved = JSON.parse(readFileSync(manifest, 'utf8'))
  if (saved.version !== 1 || saved.source !== source || JSON.stringify(saved.assets) !== JSON.stringify(assets)) {
    throw new Error('Frontend bundle is stale or incomplete. Run npm ci and npm run build on a supported host, then sync frontend/dist before building the s390x image.')
  }
  console.log('Portable frontend sources and asset checksums verified')
} else {
  throw new Error('Usage: node scripts/bundle-fingerprint.mjs write|verify [output-directory]')
}
