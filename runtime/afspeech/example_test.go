package afspeech_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/omniaura/agentflow/runtime/afspeech"
)

func ExampleClient_Transcribe() {
	// Stands in for the service.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"text":"Water the plants on Sunday.","language":"en","usage":{"cost":0.0001}}`)
	}))
	defer srv.Close()

	client := afspeech.New(&afspeech.HTTP{
		URL:    srv.URL,
		Client: srv.Client(), // adds the credentials in a real program
		Fields: func(r afspeech.Route) map[string]any {
			return map[string]any{"provider": map[string]any{"only": []string{r.Provider}}}
		},
	}, afspeech.Options{
		HasSpeech: func(_ context.Context, rec afspeech.Recording) (bool, error) { return len(rec.Data) > 4, nil },
		Invented:  afspeech.InventedThanks,
	})

	routes := []afspeech.Route{{Model: "vendor/large", Provider: "first"}, {Model: "vendor/small", Provider: "second"}}
	for _, data := range []string{"a made-up recording", "hush"} {
		res, err := client.Transcribe(context.Background(), afspeech.Request{
			Recording: afspeech.Recording{Data: []byte(data), Format: "ogg", Duration: 3 * time.Second},
			Routes:    routes,
			Languages: []string{"en"},
		})
		if err != nil {
			fmt.Println("tell the person that it didn't work")
			continue
		}
		if res.Outcome == afspeech.NothingHeard {
			fmt.Println("tell the person that nothing was heard")
			continue
		}
		fmt.Printf("%s: %q for $%.4f\n", res.Route.Provider, res.Text, res.Cost.USD)
	}
	// Output:
	// first: "Water the plants on Sunday." for $0.0001
	// tell the person that nothing was heard
}
