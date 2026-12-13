//go:build js && wasm

package main

import (
	"encoding/json"
	"github.com/omniaura/agentflow/internal/bench"
	"syscall/js"
)

func main() {
	js.Global().Set("preview", js.FuncOf(func(_ js.Value, args []js.Value) any {
		data, _ := json.Marshal(bench.Evaluate(bench.Request{Source: args[0].String(), Values: args[1].String()}))
		return string(data)
	}))
	select {}
}
