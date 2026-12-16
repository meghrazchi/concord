// The message viewer. The console embeds it in an iframe with
// sandbox="allow-scripts allow-popups allow-popups-to-escape-sandbox" and
// without allow-same-origin, so the document has an opaque origin: it can
// reach neither the console's DOM, nor its cookies, nor the API. Its CSP
// (default-src 'none', no remote images, no frames, no forms) blocks tracking
// pixels and remote content. Messages are parsed with DOMParser, stripped of
// active content and adopted node by node (no innerHTML, no script runs).
'use strict'

const removedTags = new Set(['script', 'iframe', 'frame', 'frameset', 'object', 'embed', 'applet', 'link', 'meta', 'base', 'form', 'input', 'button', 'textarea', 'select', 'audio', 'video', 'source', 'track', 'portal', 'template', 'noscript'])
const safeProtocols = new Set(['http:', 'https:', 'mailto:'])

function isSafeLink(value) {
  try {
    return safeProtocols.has(new URL(value, 'https://invalid.example/').protocol)
  } catch {
    return false
  }
}

function clean(root) {
  for (const image of Array.from(root.querySelectorAll('img'))) {
    // Remote images are never loaded (tracking pixels): show the alt text.
    const alt = image.getAttribute('alt')
    image.replaceWith(root.ownerDocument.createTextNode(alt ? `[image: ${alt}]` : ''))
  }
  for (const element of Array.from(root.querySelectorAll('*'))) {
    if (removedTags.has(element.localName)) {
      element.remove()
      continue
    }
    for (const attribute of Array.from(element.attributes)) {
      const name = attribute.name.toLowerCase()
      if (name.startsWith('on') || name === 'srcdoc' || name === 'formaction') element.removeAttribute(attribute.name)
      else if (name === 'src' || name === 'srcset' || name === 'background' || name === 'poster') element.removeAttribute(attribute.name)
      else if (name === 'href' && !isSafeLink(attribute.value)) element.removeAttribute(attribute.name)
    }
    if (element.localName === 'a' && element.hasAttribute('href')) {
      element.setAttribute('target', '_blank')
      element.setAttribute('rel', 'noopener noreferrer nofollow')
    }
  }
}

function render(html) {
  const parsed = new DOMParser().parseFromString(html, 'text/html')
  clean(parsed.body)
  const nodes = Array.from(parsed.body.childNodes).map((node) => document.importNode(node, true))
  document.body.replaceChildren(...nodes)
  const height = Math.ceil(document.documentElement.scrollHeight)
  parent.postMessage({ type: 'concord-viewer-height', height }, '*')
}

window.addEventListener('message', (event) => {
  if (event.source !== parent) return
  const data = event.data
  if (data && data.type === 'concord-viewer-render' && typeof data.html === 'string') render(data.html)
})
parent.postMessage({ type: 'concord-viewer-ready' }, '*')
