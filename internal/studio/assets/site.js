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
  actual = result.Error || !result.Code ? undefined : result.Output
  compare()
  clearTimeout(timer)
  el('error').textContent = result.Error || ''
  el('output').textContent = result.Output || ''
  el('docs').textContent = (result.Docs || []).join('\n')
  el('code').textContent = result.Code || ''
}

function failed() {
  worker?.terminate()
  worker = null
  show({ Error: 'Preview unavailable. Check your source and retry.' })
}

async function run() {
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
    const res = await fetch('/preview', {method:'POST', headers:{'Content-Type':'application/json'}, body:JSON.stringify(input)})
    const result = res.ok ? await res.json() :
      { Error: (await res.text()).trim() || 'Preview request failed (' + res.status + ').' }
    if (id === sequence) show(result)
  } catch {
    if (id === sequence) failed()
  }
}

el('run').onclick = run
el('file').onchange = event => {
  const select = event.target
  el('expected').value = ''
  el('source').value = select.value
  el('values').value = [el('values').defaultValue,'{"project":{"name":"AgentFlow"}}'][select.selectedIndex] || '{}'
  run()
}
for (const id of ['source','values']) el(id).oninput = () => {
  ++sequence
  show({Output:'Run preview to see changes.'})
}
run()
