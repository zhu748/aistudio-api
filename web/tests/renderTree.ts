import { createRenderer } from 'vue'

// Render the actual controls and keyed rows, including v-model and the link targets.
export class Node extends EventTarget {
  constructor(readonly tag: string, public text = '') { super() }
  parent: Node | null = null
  moved = false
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
  get descendants(): Node[] { return this.children.flatMap(child => [child, ...child.descendants]) }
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
    if (node.parent) node.moved = true
    detach(node)
    node.parent = parent
    const index = anchor ? parent.children.indexOf(anchor) : -1
    parent.children.splice(index < 0 ? parent.children.length : index, 0, node)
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
