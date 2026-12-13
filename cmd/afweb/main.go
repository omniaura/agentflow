// Command afweb prints the public page without accessing a local project.
package main

import (
	"context"
	"github.com/omniaura/agentflow/internal/studio"
	"os"
)

func main() {
	if err := studio.Render(context.Background(), os.Stdout); err != nil {
		panic(err)
	}
}
