const el = id => document.getElementById(id)
let worker, sequence = 0, timer

let actual
function compare() {
  const expected = el('expected').value
  el('comparison').textContent = !expected || actual === undefined ? '' :
    actual === expected ? 'Pass · exact match' : 'Mismatch · compare the rendered text above'
}
el('expected').oninput = compare

function show(result) {
  actual = result.Error || !result.Code || !result.Titles?.length ? undefined : result.Output
  compare()
  clearTimeout(timer)
  el('error').textContent = result.Error || ''
  el('output').textContent = result.Output || ''
  el('docs').textContent = (result.Docs || []).join('\n')
  el('code').textContent = result.Code || ''
  document.querySelector('.bar a').hidden = !result.Code
  el('size').textContent = actual ? Array.from(actual).length + ' characters · ' + new TextEncoder().encode(actual).length + ' bytes' : ''
  document.dispatchEvent(new CustomEvent('preview', {detail: result}))
}

function failed() {
  worker?.terminate()
  worker = null
  show({ Error: 'Preview unavailable. Check your source and retry.' })
}

let delayed
async function run() {
  clearTimeout(delayed)
  if (document.querySelector('#controls [aria-invalid]')) return
  const id = ++sequence
  const input = { Source: el('source').value, Values: el('values').value }
  show({Output:'Rendering…'})
  timer = setTimeout(() => { if (sequence === id) { ++sequence; failed() } }, 20000)
  try {
    if (el('wasm')) {
      if (!worker) {
        worker = new Worker('/assets/worker.js')
        worker.onerror = failed
        worker.onmessageerror = failed
        worker.onmessage = ({data}) => { if (data.id === sequence) show(data.result) }
      }
      worker.postMessage({id,input})
      return
    }
    input.Name = el('current').dataset.project
    const res = await fetch('/preview', {method:'POST', headers:{'Content-Type':'application/json'}, body:JSON.stringify(input)})
    const result = res.ok ? await res.json() :
      { Error: (await res.text()).trim() || 'Preview request failed (' + res.status + ').' }
    if (id === sequence) show(result)
  } catch {
    if (id === sequence) failed()
  }
}

el('run').onclick = () => {
  run()
  if (matchMedia('(max-width:760px)').matches) el('run').scrollIntoView({block:'start'})
}
document.querySelector('.edit').addEventListener('keydown', event => {
  if (event.key === 'Enter' && (event.metaKey || event.ctrlKey) && !event.isComposing) {
    event.preventDefault()
    if (!event.repeat) el('run').click()
  }
})
document.querySelector('.bar a').onclick = () => { el('generated').open = true }
if (location.hash === '#generated') el('generated').open = true

if (navigator.clipboard?.writeText) {
  for (const block of document.querySelectorAll('#code, #guide pre')) {
    const button = document.createElement('button')
    button.type = 'button'
    button.className = 'copy'
    button.setAttribute('aria-live', 'polite')
    const label = block.id === 'code' ? 'Copy Go' : 'Copy commands'
    let reset
    button.textContent = label
    button.onclick = async () => {
      try {
        await navigator.clipboard.writeText(block.textContent)
        button.textContent = 'Copied'
      } catch {
        button.textContent = 'Select and copy manually'
      }
      clearTimeout(reset)
      reset = setTimeout(() => { button.textContent = label }, 2000)
    }
    if (block.id === 'code') {
      button.hidden = !block.textContent
      block.before(button)
      document.addEventListener('preview', () => {
        button.hidden = !block.textContent
        button.textContent = label
      })
    } else block.after(button)
  }
}
