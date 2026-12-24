// The block editor's model and its MJML. The editor writes a fixed layout, one
// block per line, and reads back only what it wrote itself: a source that does
// not regenerate byte for byte was edited by hand and stays in source mode, so
// opening a template never silently rewrites it. No DOM parser is used (it is a
// Trusted Types sink).

export type BlockKind = 'heading' | 'text' | 'button' | 'image' | 'divider' | 'spacer'

export interface Block {
  kind: BlockKind
  /** Heading, paragraph, button label or image description. */
  text: string
  /** Link of a button or address of an image. */
  url: string
}

export const blockLabels: Record<BlockKind, string> = {
  heading: 'Heading',
  text: 'Paragraph',
  button: 'Button',
  image: 'Image',
  divider: 'Divider',
  spacer: 'Space',
}

export const newBlock = (kind: BlockKind): Block => ({ kind, text: '', url: '' })

/** Liquid placeholders and tags, which must reach the template untouched. */
const liquid = /(\{\{.*?\}\}|\{%.*?%\})/

function escapeOutsideLiquid(value: string, escapeQuotes: boolean): string {
  return value
    .split(liquid)
    .map((part, index) => {
      if (index % 2 === 1) return part
      const escaped = part.replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('>', '&gt;')
      return escapeQuotes ? escaped.replaceAll('"', '&quot;') : escaped
    })
    .join('')
}

const unescape = (value: string) =>
  value
    .replaceAll('&lt;', '<')
    .replaceAll('&gt;', '>')
    .replaceAll('&quot;', '"')
    .replaceAll('&amp;', '&')

const content = (value: string) => escapeOutsideLiquid(value, false).replaceAll('\n', '<br />')
const attribute = (value: string) => escapeOutsideLiquid(value.replaceAll('\n', ' '), true)

function line(block: Block): string {
  switch (block.kind) {
    case 'heading':
      return `<mj-text font-size="24px" font-weight="700">${content(block.text)}</mj-text>`
    case 'text':
      return `<mj-text>${content(block.text)}</mj-text>`
    case 'button':
      return `<mj-button href="${attribute(block.url)}">${content(block.text)}</mj-button>`
    case 'image':
      return `<mj-image src="${attribute(block.url)}" alt="${attribute(block.text)}" />`
    case 'divider':
      return '<mj-divider />'
    case 'spacer':
      return '<mj-spacer height="24px" />'
  }
}

const head = ['<mjml>', '  <mj-body>', '    <mj-section>', '      <mj-column>']
const tail = ['      </mj-column>', '    </mj-section>', '  </mj-body>', '</mjml>']
const indent = '        '

export function toMjml(blocks: readonly Block[]): string {
  return [...head, ...blocks.map((block) => indent + line(block)), ...tail].join('\n')
}

const text = (value: string) => unescape(value.replaceAll('<br />', '\n'))

const readers: [RegExp, (match: string[]) => Block][] = [
  [
    /^<mj-text font-size="24px" font-weight="700">(.*)<\/mj-text>$/,
    ([, body = '']) => ({ kind: 'heading', text: text(body), url: '' }),
  ],
  [/^<mj-text>(.*)<\/mj-text>$/, ([, body = '']) => ({ kind: 'text', text: text(body), url: '' })],
  [
    /^<mj-button href="([^"]*)">(.*)<\/mj-button>$/,
    ([, url = '', body = '']) => ({ kind: 'button', text: text(body), url: unescape(url) }),
  ],
  [
    /^<mj-image src="([^"]*)" alt="([^"]*)" \/>$/,
    ([, url = '', alt = '']) => ({ kind: 'image', text: unescape(alt), url: unescape(url) }),
  ],
  [/^<mj-divider \/>$/, () => newBlock('divider')],
  [/^<mj-spacer height="24px" \/>$/, () => newBlock('spacer')],
]

/** The blocks of a source the editor wrote, or undefined for any other one. */
export function fromMjml(source: string): Block[] | undefined {
  const lines = source.split('\n')
  const blocks: Block[] = []
  for (const raw of lines.slice(head.length, lines.length - tail.length)) {
    const trimmed = raw.slice(indent.length)
    const reader = readers.find(([pattern]) => pattern.test(trimmed))
    if (!reader) return undefined
    blocks.push(reader[1](reader[0].exec(trimmed) ?? []))
  }
  return toMjml(blocks) === source ? blocks : undefined
}
