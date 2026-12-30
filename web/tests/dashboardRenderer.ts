import { plugin } from 'bun'
import { createRenderer } from 'vue'
import { compileScript, compileTemplate, parse } from 'vue/compiler-sfc'

plugin({ name: 'dashboard-controls', setup(build) {
  build.onLoad({ filter: /\/(?:OnlineUpdate|CookieKeepaliveCard|ConfigSwitch|FieldHelpTip|SettingsCardHeader|StatsTables|UsageBreakdown|ModelAccounts|ModelStatsTable|ModelDetails|RequestTrend|AccountHealth|AccountPoolSummary|Sidebar|GatewayMark|AccountRow|AccountActivateButton|ModelQuotaGrid|Button|SegmentedControl|Topbar|PageLoadError|RequestHistoryResults)\.vue$/ }, async ({ path }) => {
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

// Render the actual controls and keyed rows, including v-model and the link targets.
export class Node extends EventTarget {
  constructor(readonly tag: string, public text = '') { super() }
  parent: Node | null = null
  children: Node[] = []
  props: Record<string, unknown> = {}
  style = { display: '' } // v-show
  checked = false
  selected = false
  selectedIndex = -1
  value = ''
  getRootNode() { return document }
  get options() { return this.children.filter(node => node.tag === 'option') }
  get label(): string { return this.text + this.children.map(node => node.label).join('') }
  find(tag: string, role?: string): Node[] {
    return this.children.flatMap(node => node.tag === tag && (!role || node.props.role === role) ? [node] : node.find(tag, role))
  }
}
function detach(node: Node) {
  if (node.parent) node.parent.children.splice(node.parent.children.indexOf(node), 1)
  node.parent = null
}
export const renderer = createRenderer<Node, Node>({
  createElement: tag => new Node(tag), createText: text => new Node('#text', text), createComment: () => new Node('#comment'),
  insert(node, parent, anchor) {
    detach(node)
    node.parent = parent
    parent.children.splice(anchor ? parent.children.indexOf(anchor) : parent.children.length, 0, node)
  },
  remove: detach, setText(node, text) { node.text = text }, setElementText(node, text) {
    for (const child of node.children) child.parent = null
    node.children.length = 0
    node.text = text
  },
  patchProp(node, key, _, value) { node.props[key] = value; if (key === 'value') node.value = value },
  parentNode: node => node.parent,
  nextSibling: node => node.parent?.children[node.parent.children.indexOf(node) + 1] ?? null,
})
