// Project files are written only by the local Save action.
const source = el('source'), values = el('values')
const normalize = text => text.replace(/\r\n?/g, '\n')
const catalog = Array.from(el('catalog').content.querySelectorAll('option'))
const files = catalog.map((option, i) => ({
  name: option.textContent, source: normalize(option.value), disk: normalize(option.value), revision: option.dataset.revision,
  group: i < catalog.length - 3 ? 'Project' : 'Examples',
  values: [values.defaultValue, '{"project":{"name":"AgentFlow"}}', '{}'][i - catalog.length + 3]
}))
let active, fillNext = false
const narrow = matchMedia('(max-width: 980px)')

function browse(open) {
  el('browser').hidden = !open
  el('browse').setAttribute('aria-expanded', open)
  document.querySelector('.workspace').classList.toggle('expanded', open)
}
el('browse').onclick = () => browse(el('browser').hidden)
browse(!narrow.matches)

function tree() {
  const query = el('filter').value.trim().toLowerCase()
  const folders = new Map()
  el('tree').replaceChildren()
  for (const file of files) {
    if (query && !file.name.toLowerCase().includes(query) && !file.source.toLowerCase().includes(query)) continue
    const path = file.name.split('/')
    const name = path.pop()
    let parent = el('tree'), key = ''
    for (const part of [file.group, ...path]) {
      key += '/' + part
      if (!folders.has(key)) {
        const folder = document.createElement('details')
        const title = document.createElement('summary')
        title.textContent = part
        folder.append(title)
        folder.open = true
        parent.append(folder)
        folders.set(key, folder)
      }
      parent = folders.get(key)
    }
    const button = document.createElement('button')
    button.textContent = name
    button.title = file.name
    button.setAttribute('aria-current', file === active)
    button.onclick = () => {
      choose(file)
      if (narrow.matches) browse(false)
    }
    parent.append(button)
  }
  if (!folders.size) el('tree').textContent = 'No matching files'
}
el('filter').oninput = tree

function choose(file) {
  if (active) Object.assign(active, {source:source.value, values:fillNext ? undefined : values.value})
  active = file
  el('current').textContent = file.name
  if (file.group === 'Project') el('current').dataset.project = file.name
  else delete el('current').dataset.project
  document.dispatchEvent(new Event('filechange'))
  source.value = file.source
  values.value = file.values ?? '{}'
  fillNext = file.values === undefined
  for (const input of [source, values]) {
    input.scrollTop = 0
    input.dispatchEvent(new Event('refresh'))
  }
  tree()
  const selected = el('tree').querySelector('[aria-current=true]')
  if (selected) el('tree').scrollTop += selected.getBoundingClientRect().top - el('tree').getBoundingClientRect().top - 120
  outline()
  inputs(!fillNext)
  run()
}

function outline() {
  el('outline').replaceChildren()
  const matches = [...source.value.matchAll(/^\.(?:title|tool|agent|route|output|pattern|toolset)[ \t]+(.+)$/gm)]
  if (matches.length < 2) return
  for (const match of matches) {
    const button = document.createElement('button')
    button.className = 'copy'
    button.textContent = match[1]
    button.onclick = () => {
      source.focus()
      source.setSelectionRange(match.index, match.index + match[0].length)
      // Scroll the native editor to the selection, including wrapped lines.
      const mirror = source.previousElementSibling
      if (mirror?.tagName === 'PRE' && mirror.textContent) {
        const walker = document.createTreeWalker(mirror, NodeFilter.SHOW_TEXT)
        let offset = match.index
        while (walker.nextNode()) {
          const node = walker.currentNode
          if (offset >= node.length) { offset -= node.length; continue }
          const range = new Range()
          range.setStart(node, offset)
          range.setEnd(node, offset + 1)
          source.scrollTop += range.getBoundingClientRect().top - source.getBoundingClientRect().top - 10
          break
        }
      }
    }
    el('outline').append(button)
  }
}

async function openFiles(list) {
  const selected = Array.from(list)
  const notice = el('notice')
  if (!selected.length) return
  if (selected.some(f => !/\.af$/i.test(f.name) || f.size > 65536) ||
      selected.length + files.length > 1003 || selected.reduce((n,f)=>n+f.size,0) > 4194304) {
    notice.textContent = 'Choose .af files up to 64 KiB each and 4 MiB per batch (1,000 files total).'
    return
  }
  try {
    const imported = await Promise.all(selected.map(async file => ({
      group:'Opened', name:file.name, source:new TextDecoder('utf-8',{fatal:true}).decode(await file.arrayBuffer())
    })))
    files.unshift(...imported)
    el('filter').value = ''
    notice.textContent = 'Opened ' + imported.length + ' locally. Originals are unchanged.'
    choose(imported[0])
    if (imported.length > 1) browse(true)
  } catch {
    notice.textContent = 'Could not open those files. Choose UTF-8 AgentFlow text.'
  }
}
el('open').onclick = () => el('upload').click()
el('upload').onchange = event => {
  openFiles(event.target.files)
  event.target.value = ''
}
for (const type of ['dragover','drop']) document.addEventListener(type, event => {
  if (!event.dataTransfer.types.includes('Files')) return
  event.preventDefault()
  document.querySelector('.bench').classList.toggle('dragging', type !== 'drop')
  if (type === 'drop') openFiles(event.dataTransfer.files)
})

document.addEventListener('dragleave', event => {
  if (!event.relatedTarget) document.querySelector('.bench').classList.remove('dragging')
})

// Index primitive values in validated JSON. Patch a single literal so other
// fields (including 64-bit integers), ordering and formatting stay untouched.
function literals(text) {
  const tokens = text.matchAll(/"(?:\\.|[^"\\])*"|[{}\[\]]|true|false|null|-?[\d.eE+-]+/g)
  const stack = [], fields = []
  let key = ''
  for (const {0:raw,index} of tokens) {
    if (raw === '}' || raw === ']') { stack.pop(); continue }
    if (raw.startsWith('"') && /^\s*:/.test(text.slice(index + raw.length))) {
      key = JSON.parse(raw)
      continue
    }
    const parent = stack.at(-1)
    const path = parent ? [...parent.path, parent.array ? parent.next++ : key] : []
    if (raw === '{' || raw === '[') {
      if (stack.length >= 64) return []
      stack.push({path,array:raw === '[',next:0})
    } else if (raw !== 'null') {
      fields.push({path:path.join('.'),raw,index})
      if (fields.length > 200) return []
    }
  }
  return fields
}

function inputs(useFields) {
  let fields = [], error = ''
  try {
    const data = JSON.parse(values.value)
    if (!data || Array.isArray(data) || typeof data !== 'object') error = 'Use a JSON object.'
    else if (values.value.length <= 65536) fields = literals(values.value)
  } catch { error = 'Invalid JSON. Check quotes, commas and brackets.' }
  el('validation').textContent = error
  el('fields').disabled = !fields.length
  const form = useFields && fields.length > 0
  el('fields').setAttribute('aria-pressed', form)
  el('json').setAttribute('aria-pressed', !form)
  el('raw').hidden = form
  const controls = el('controls')
  controls.hidden = !form
  controls.replaceChildren()
  values.dispatchEvent(new Event('refresh'))
  if (!form) return
  for (const field of fields) {
    const label = document.createElement('label')
    const value = JSON.parse(field.raw)
    const input = document.createElement(typeof value === 'string' && /[\r\n]/.test(value) ? 'textarea' : 'input')
    const bool = typeof value === 'boolean'
    if (bool) { input.type = 'checkbox'; input.checked = value }
    else input.value = typeof value === 'number' ? field.raw : value
    label.append(field.path, input)
    controls.append(label)
    input.oninput = () => {
      const raw = bool ? String(input.checked) : typeof value === 'number' ? input.value : JSON.stringify(input.value)
      if (typeof value === 'number' && !/^-?(?:0|[1-9]\d*)(?:\.\d+)?(?:[eE][+-]?\d+)?$/.test(raw)) {
        el('validation').textContent = 'Enter a JSON number for ' + field.path
        input.setAttribute('aria-invalid','true')
        values.dispatchEvent(new Event('refresh'))
        ++sequence
        clearTimeout(delayed)
        show({Output:'Correct the highlighted number to preview.'})
        return
      }
      input.removeAttribute('aria-invalid')
      if (!controls.querySelector('[aria-invalid]')) el('validation').textContent = ''
      values.value = values.value.slice(0,field.index) + raw + values.value.slice(field.index + field.raw.length)
      for (const other of fields) if (other.index > field.index) other.index += raw.length - field.raw.length
      field.raw = raw
      values.dispatchEvent(new Event('refresh'))
      changed()
    }
  }
}
el('fields').onclick = () => inputs(true)
el('json').onclick = () => inputs(false)
el('sample').onclick = () => {
  if (values.value.trim() !== '{}' && !confirm('Replace current inputs with sample values?')) return
  inputs(false)
  fillNext = true
  run()
}
document.addEventListener('preview', ({detail}) => {
  if (!fillNext || (!detail.Sample && !detail.Error && !detail.Code)) return
  fillNext = false
  if (!detail.Sample) return
  values.value = detail.Sample
  inputs(true)
  if (detail.Sample !== '{}') run()
})

function changed() {
  fillNext = false
  ++sequence
  show({Output:'Run preview to see changes.'})
  clearTimeout(delayed)
  if (!el('controls').querySelector('[aria-invalid]')) delayed = setTimeout(run, 400)
}
values.oninput = () => { inputs(false); changed() }
source.oninput = () => { outline(); changed() }
if (el('wasm')) choose(files[0])
