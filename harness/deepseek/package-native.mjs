import { readFile, writeFile, copyFile, mkdtemp, rm } from 'node:fs/promises'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { tmpdir } from 'node:os'
import { execFileSync } from 'node:child_process'
import { createHash } from 'node:crypto'

const root = dirname(fileURLToPath(import.meta.url))
const native = join(root, 'native')
const locales = Object.fromEntries(await Promise.all(['en', 'zh'].map(async language => [language, JSON.parse(await readFile(join(native, 'locale', language + '.json'), 'utf8'))])))
const packageManifest = JSON.parse(await readFile(join(native, 'package.json'), 'utf8'))
const clientPath = join(native, 'client.js')
const source = await readFile(clientPath, 'utf8')
await writeFile(clientPath, source
  .replace(/const pluginVersion = \/\* PLUGIN_VERSION \*\/ '[^']+'/, `const pluginVersion = /* PLUGIN_VERSION */ '${packageManifest.version}'`)
  .replace(/const dictionaries = \/\* LOCALES \*\/ [^\n]*/, 'const dictionaries = /* LOCALES */ ' + JSON.stringify(locales)))
const temp = await mkdtemp(join(tmpdir(), 'novelbuilder-dsh-pack-'))
try {
  const [result] = JSON.parse(execFileSync('npm', ['pack', '--ignore-scripts', '--json', '--pack-destination', temp], { cwd: native, encoding: 'utf8' }))
  const files = result.files.map(file => file.path).sort()
  for (const required of ['package.json', 'index.js', 'service.js', 'model-bridge.js', 'workspace-session.js', 'client.js', 'cordis.patch.yml', 'locale/en.json', 'locale/zh.json', 'icon.svg', 'README.md']) {
    if (!files.includes(required)) throw new Error('Missing package file: ' + required)
  }
  if (files.some(file => /(?:tests|node_modules|\.env|lock|credentials)/.test(file))) throw new Error('Unexpected file in plugin package')
  const archive = join(root, 'native.tgz')
  await copyFile(join(temp, result.filename), archive)
  const sha256 = createHash('sha256').update(await readFile(archive)).digest('hex')
  await writeFile(join(root, 'native.sha256'), sha256 + '  native.tgz\n')
  console.log(JSON.stringify({ name: result.name, version: result.version, sha256, files, size: result.size }, null, 2))
} finally { await rm(temp, { recursive: true, force: true }) }
