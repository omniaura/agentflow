importScripts('/wasm_exec.js')
const go = new Go()
const ready = WebAssembly.instantiateStreaming(fetch('/af.wasm'), go.importObject)
  .then(({instance}) => { go.run(instance) })

onmessage = async ({data: {id,input}}) => {
  try {
    await ready
    postMessage({id,result:JSON.parse(preview(input.Source,input.Values))})
  } catch {
    postMessage({id,result:{Error:'Could not load the compiler. Reload the page to retry.'}})
  }
}
