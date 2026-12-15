// Keep the textarea as the sole editing, selection and accessibility surface.
if (window.Prism) {
  const type = /\b(?:string|int|bool|float|float32|float64|object|array|number|boolean)\b/
  const grammars = {
    af: {
      comment: /^[ \t]*#(?!#|[ \t]*\p{Extended_Pictographic}).*/mu,
      directive: {
        pattern: /^[ \t]*\.[a-z][\w-]*(?:[ \t]+[^\s<]+){0,2}/m,
        inside: {keyword: /\.[\w-]+/, type, variable: /[\w.-]+/}
      },
      tag: {
        pattern: /<(?:else|[!?*/][^<>\r\n]*)>/,
        inside: {
          operator: /^<[!?*/]?|>$|==|!=/,
          keyword: /\b(?:else|as)\b/,
          type, variable: /[\w.]+/
        }
      }
    },
    docs: {
      keyword: /^(?:agent|output|toolset|tool|pattern|GET|POST|DELETE|PUT|PATCH)\b/m,
      type, variable: /^[ \t]*[\w.]+/m
    },
    shell: {keyword: /^(?:go|af)\b/m, function: /\b(?:install|dev|gen)\b/, string: /(?:github\.com\/|\.\/)\S+/},
    json: Prism.languages.json,
    go: Prism.languages.go
  }

  function paint(node, text, language) {
    // Build text nodes even for HTML-looking prompts. Bound work on large pastes.
    if (text.length > 65536) return false
    const fragment = document.createDocumentFragment()
    function append(parent, tokens) {
      for (const token of tokens) {
        if (typeof token === 'string') parent.append(token)
        else {
          const span = document.createElement('span')
          span.className = 'token ' + token.type
          if (Array.isArray(token.content)) append(span, token.content)
          else span.textContent = token.content
          parent.append(span)
        }
      }
    }
    try {
      append(fragment, Prism.tokenize(text, grammars[language]))
      node.replaceChildren(fragment)
      return true
    } catch {
      return false
    }
  }

  for (const [id, language] of [['source','af'], ['values','json']]) {
    const input = document.getElementById(id)
    const wrapper = document.createElement('div')
    wrapper.className = 'editor'
    const mirror = document.createElement('pre')
    mirror.setAttribute('aria-hidden', 'true')
    input.before(wrapper)
    wrapper.append(mirror, input)
    const sync = () => {
      mirror.scrollTop = input.scrollTop
      mirror.scrollLeft = input.scrollLeft
    }
    function refresh() {
      const text = input.value
      wrapper.classList.toggle('painted', paint(mirror, text.endsWith('\n') ? text + ' ' : text, language))
      sync()
    }
    input.addEventListener('input', refresh)
    input.addEventListener('scroll', sync)
    if (window.ResizeObserver) new ResizeObserver(sync).observe(input)
    input.addEventListener('refresh', refresh)
    if (id === 'source') document.addEventListener('preview', ({detail}) => {
      const parts = detail?.Highlights
      if (!parts || parts.map(part => part[1]).join('') !== input.value) return
      const fragment = document.createDocumentFragment()
      for (const [type, text] of parts) {
        if (!type || type === 'string') fragment.append(text)
        else {
          const span = document.createElement('span')
          span.className = 'token ' + type
          span.textContent = text
          fragment.append(span)
        }
      }
      if (input.value.endsWith('\n')) fragment.append(' ')
      mirror.replaceChildren(fragment)
      wrapper.classList.add('painted')
      sync()
    })
    refresh()
  }
  for (const node of document.querySelectorAll('#guide pre')) paint(node, node.textContent, 'shell')
  document.addEventListener('preview', () => {
    for (const [id, language] of [['code','go'], ['docs','docs']]) {
      const node = document.getElementById(id)
      paint(node, node.textContent, language)
    }
  })
}
