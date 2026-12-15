// Loaded only by af dev. Requests are serialized so an older refresh cannot
// overwrite a newer save acknowledgement.
const projectFile = file => file?.group === 'Project'
const dirty = file => (file === active ? source.value : file.source) !== file.disk
let version = '', pending = Promise.resolve(), polling = false, writing = false
let selectedCase, rendered, message = '', caseError = ''

function controlsForFile() {
  const local = projectFile(active)
  el('local').hidden = !local
  el('save').hidden = !local
  if (!local) return
  const conflict = active.conflict
  const modified = dirty(active)
  el('save').disabled = writing || !modified || !!conflict
  el('saveCase').disabled = writing || modified || !!conflict || !el('prompt').value ||
    !rendered || !!caseError || !el('caseName').value.trim()
  el('reload').hidden = !conflict?.Revision
  el('status').textContent = message.includes('Previous version retained') ? message : conflict ?
    (conflict.Revision ? 'Changed on disk. Your draft is preserved. Copy it before reloading.' :
      'Removed on disk. Your draft is preserved in this tab.') :
    message || (modified ? 'Unsaved changes' : !el('prompt').value && el('prompt').options.length > 2 ? 'Choose a prompt to save a case.' : 'Up to date')
  el('caseStatus').textContent = caseError || (selectedCase && rendered ?
    (rendered.Output === selectedCase.Want ? 'Case passed' : 'Output differs from the saved case') : '')
}

function listCases() {
  const title = el('prompt').value
  const select = el('cases')
  select.replaceChildren(new Option('Current inputs', ''))
  for (const [i, c] of (active.tests || []).entries()) {
    if (title && c.Title !== title) continue
    select.add(new Option(title ? c.Label : c.Title + ' · ' + c.Label, String(i)))
    if (selectedCase?.Title === c.Title && selectedCase.Label === c.Label) {
      select.value = String(i)
      selectedCase = c
    }
  }
  if (!select.value) selectedCase = undefined
}

function refreshDraft(file, incoming) {
  const text = normalize(incoming.Source)
  file.disk = text
  file.revision = incoming.Revision
  file.conflict = null
  if (file !== active) { file.source = text; return }
  if (source.value !== text) {
    const {selectionStart, selectionEnd, scrollTop} = source
    source.value = text
    source.setSelectionRange(selectionStart, selectionEnd)
    source.scrollTop = scrollTop
    source.dispatchEvent(new Event('refresh'))
    outline()
    message = 'Reloaded from disk'
  }
  file.source = text
}

function reconcile(rows, saved, submitted) {
  const remaining = new Map(rows.map(row => [row.Name, row]))
  let rerun = false, rebuild = false
  for (const file of files.filter(projectFile)) {
    const incoming = remaining.get(file.name)
    remaining.delete(file.name)
    if (!incoming) {
      if (file === active || dirty(file)) file.conflict = {}
      else { files.splice(files.indexOf(file), 1); rebuild = true }
      continue
    }
    if (file.revision === incoming.Revision) { file.conflict = null; continue }
    const text = normalize(incoming.Source)
    const draft = file === active ? source.value : file.source
    if (file === saved && submitted === text) {
      // The user may have typed again while the write was in flight.
      file.disk = text
      file.revision = incoming.Revision
      file.conflict = null
      if (file === active) message = draft === text ? 'Saved' : 'Unsaved changes'
    } else if (dirty(file) && draft !== text) {
      file.conflict = incoming
    } else {
      refreshDraft(file, incoming)
    }
    rerun = true
  }
  for (const row of remaining.values()) {
    const text = normalize(row.Source)
    files.unshift({group:'Project', name:row.Name, source:text, disk:text, revision:row.Revision})
    rebuild = true
  }
  if (rebuild) tree()
  if ((rebuild || rerun) && projectFile(active) && !active.conflict) run()
}

function request(action) {
  const file = active
  const edit = action !== 'sync'
  const body = {Action:action, Name:projectFile(file) ? file.name : '', Revision:file.revision}
  if (edit) {
    if (writing || !projectFile(file)) return
    writing = true
    if (action === 'save') body.Source = source.value
    else Object.assign(body, {Title:el('prompt').value, Label:el('caseName').value.trim(), Values:values.value})
    controlsForFile()
  }
  pending = pending.then(async () => {
    try {
      if (!edit && file !== active) return
      body.Since = version
      const res = await fetch('/disk', {method:'POST', headers:{'Content-Type':'application/json'}, body:JSON.stringify(body)})
      if (!res.ok) throw new Error((await res.text()).trim())
      const data = await res.json()
      if (data.Files) reconcile(data.Files, action === 'save' ? file : null, body.Source)
      version = data.Version
      if (file === active && projectFile(file)) {
        if (message.startsWith('Refresh failed')) message = ''
        caseError = data.CaseError || ''
        const tests = data.Cases || []
        if (JSON.stringify(tests) !== JSON.stringify(file.tests)) {
          file.tests = tests
          listCases()
        }
        if (action === 'case') {
          message = 'Saved case “' + body.Label + '”'
          if (el('prompt').value === body.Title && values.value === body.Values) {
            selectedCase = tests.find(c => c.Title === body.Title && c.Label === body.Label)
            listCases()
          }
          if (el('caseName').value.trim() === body.Label) el('caseName').value = ''
        }
      }
    } catch (e) {
      if (file === active) message = (edit ? 'Save failed · ' : 'Refresh failed · ') + e.message
    } finally {
      if (edit) writing = false
      controlsForFile()
    }
  })
  return pending
}

document.addEventListener('filechange', () => {
  selectedCase = rendered = undefined
  message = caseError = ''
  el('caseName').value = ''
  el('prompt').replaceChildren(new Option('All prompts', ''))
  listCases()
  request('sync')
})
document.addEventListener('preview', ({detail}) => {
  if (!projectFile(active)) { controlsForFile(); return }
  rendered = detail.Code && !detail.Error ? detail : null
  if (detail.Titles) {
    const select = el('prompt')
    const previous = select.value
    if (JSON.stringify(Array.from(select.options, o => o.value).slice(1)) !== JSON.stringify(detail.Titles)) {
      select.replaceChildren(new Option('All prompts', ''))
      for (const title of detail.Titles) select.add(new Option(title, title))
      select.value = detail.Titles.includes(previous) ? previous : detail.Titles.length === 1 ? detail.Titles[0] : ''
      listCases()
      if (previous && previous !== select.value) { run(); return }
    }
  }
  controlsForFile()
})
el('prompt').onchange = () => {
  message = ''
  selectedCase = undefined
  listCases()
  run()
}
el('cases').onchange = event => {
  message = ''
  selectedCase = active.tests?.[event.target.value]
  if (selectedCase) {
    el('prompt').value = selectedCase.Title
    values.value = selectedCase.Values
    inputs(true)
    listCases()
    run()
  } else controlsForFile()
}
el('caseName').oninput = controlsForFile
el('save').onclick = () => request('save')
el('saveCase').onclick = () => request('case')
el('reload').onclick = () => {
  if (!active.conflict?.Revision || !confirm('Discard your browser draft and load the disk version?')) return
  refreshDraft(active, active.conflict)
  run()
  request('sync')
}
source.addEventListener('input', () => { message = ''; controlsForFile() })
document.addEventListener('keydown', event => {
  if (projectFile(active) && (event.ctrlKey || event.metaKey) && event.key.toLowerCase() === 's') {
    event.preventDefault()
    el('save').click()
  }
})
window.addEventListener('beforeunload', event => {
  if (files.some(file => projectFile(file) && dirty(file))) {
    event.preventDefault()
    event.returnValue = true
  }
})
function poll() {
  if (polling || document.hidden) return
  polling = true
  request('sync').finally(() => { polling = false })
}
window.addEventListener('focus', poll)
setInterval(poll, 1800)
choose(files[0])
