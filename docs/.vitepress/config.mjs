import { copyFile } from 'node:fs/promises'
import { join } from 'node:path'
import { defineConfig } from 'vitepress'

const repository = 'https://github.com/LuganoPlanB/bitcoin-exposed-keys'
const sitePath = (process.env.PAGES_BASE_PATH ?? 'bitcoin-exposed-keys').replace(/^\/+|\/+$/g, '')

export default defineConfig({
  lang: 'en',
  title: 'Bitcoin Exposed Keys',
  description: 'Index on-chain Bitcoin public-key evidence and confirmed UTXOs in a local SQLite database.',
  base: sitePath ? `/${sitePath}/` : '/',
  lastUpdated: false,
  themeConfig: {
    nav: [
      { text: 'Install', link: '/#install' },
      { text: 'Scan guide', link: '/scan', activeMatch: '^/scan' },
      { text: 'PostgreSQL', link: '/postgresql', activeMatch: '^/postgresql' },
      { text: 'Reference', link: '/reference', activeMatch: '^/reference' },
    ],
    socialLinks: [{ icon: 'github', link: repository }],
    footer: {
      message: 'A <a href="https://plan-b.foundation/">Plan B Foundation</a> project',
      copyright: `Released under the <a href="${repository}/blob/main/LICENSE">MIT License</a>`,
    },
  },
  async buildEnd({ outDir }) {
    await copyFile(new URL('../../install.sh', import.meta.url), join(outDir, 'install.sh'))
  },
})
