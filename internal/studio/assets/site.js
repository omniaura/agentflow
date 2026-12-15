const el = id => document.getElementById(id)
let worker, sequence = 0, timer

function show(result) {
  const actual = result.Error || !result.Code || !result.Titles?.length ? undefined : result.Output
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
    input.Title = input.Name ? el('prompt').value : ''
    const res = await fetch('/preview', {method:'POST', headers:{'Content-Type':'application/json'}, body:JSON.stringify(input)})
    const result = res.ok ? await res.json() :
      { Error: (await res.text()).trim() || 'Preview request failed (' + res.status + ').' }
    if (id === sequence) show(result)
  } catch {
    if (id === sequence) failed()
  }
}

el('run').onclick = run
document.querySelector('.edit').addEventListener('keydown', event => {
  if (event.key === 'Enter' && (event.metaKey || event.ctrlKey) && !event.isComposing) {
    event.preventDefault()
    if (!event.repeat) el('run').click()
  }
})
document.querySelector('.bar a').onclick = () => { el('generated').open = true }
if (location.hash === '#generated') el('generated').open = true

if (navigator.clipboard?.writeText) {
  for (const snippet of document.querySelectorAll('.snippet')) {
    const block = snippet.querySelector('pre')
    const button = snippet.querySelector('button')
    const status = snippet.querySelector('[role=status]')
    let timer, attempt = 0
    function reset() {
      attempt++
      clearTimeout(timer)
      status.textContent = ''
      button.classList.remove('copied')
      button.hidden = !block.textContent
    }
    reset()
    if (block.id === 'code') document.addEventListener('preview', reset)
    button.onclick = async () => {
      reset()
      const current = attempt
      try {
        await navigator.clipboard.writeText(block.textContent)
        if (current !== attempt) return
        button.classList.add('copied')
        status.textContent = 'Copied'
      } catch {
        if (current !== attempt) return
        const range = document.createRange()
        range.selectNodeContents(block)
        const selection = window.getSelection()
        selection.removeAllRanges()
        selection.addRange(range)
        status.textContent = 'Copy manually'
      }
      timer = setTimeout(reset, 2000)
    }
  }
}
