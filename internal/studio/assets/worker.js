importScripts('/wasm_exec.js')
const go = new Go()
const ready = WebAssembly.instantiateStreaming(fetch('/af.wasm'), go.importObject)
  .then(({instance}) => {
    // Go registers preview synchronously. Its run promise lasts until exit.
    void go.run(instance).catch(error => console.error(error))
    if (typeof self.preview !== 'function') throw new Error('Missing compiler')
    return self.preview
  })

onmessage = async ({data: {id,input}}) => {
  try {
    const preview = await ready
    postMessage({id,result:JSON.parse(preview(input.Source,input.Values))})
  } catch {
    postMessage({id,result:{Error:'Could not load the compiler. Reload the page to retry.'}})
  }
}
