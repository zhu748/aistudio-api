import { plugin } from 'bun'
import { compileScript, compileTemplate, parse } from 'vue/compiler-sfc'

plugin({ name: 'dashboard-controls', setup(build) {
  build.onLoad({ filter: /\/(?:OnlineUpdate|CookieKeepaliveCard|ConfigSwitch|FieldHelpTip|SettingsCardHeader|StatsTables|UsageBreakdown|ModelAccounts|ModelStatsTable|ModelDetails|QuickApiExamples|RequestTrend|AccountHealth|AccountPoolSummary|Sidebar|GatewayMark|AccountRow|AccountActivateButton|ModelQuotaGrid|Button|SegmentedControl|Topbar|PageLoadError|RequestHistoryResults)\.vue$/ }, async ({ path }) => {
    const { descriptor } = parse(await Bun.file(path).text(), { filename: path })
    if (!descriptor.script && !descriptor.scriptSetup) {
      const { code } = compileTemplate({
        source: descriptor.template!.content, filename: path, id: 'dashboard-controls',
        compilerOptions: { hoistStatic: false }, // The in-memory renderer has no static HTML parser.
      })
      return { contents: code + '\nexport default { render }', loader: 'js' }
    }
    return { contents: compileScript(descriptor, { id: 'dashboard-controls', inlineTemplate: true }).content, loader: 'ts' }
  })
} })

export { Node, renderer } from './renderTree.ts'
