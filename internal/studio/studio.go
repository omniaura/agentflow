package studio

import (
	"context"
	"embed"
	"io"
	"net/http"

	"github.com/a-h/templ"
)

//go:generate go run github.com/a-h/templ/cmd/templ@v0.3.1118 generate
//go:embed assets
var Assets embed.FS

type File struct{ Name, Source, Revision string }

func Page(files []File, public bool) http.Handler { return templ.Handler(page(files, public)) }

const Beat = ".title Beat\nWrite music in the <!style> style at <!bpm int> BPM.\n<?drums bool>Bring in the drums after eight bars.<else>Leave space for the keys.</drums>"
const Values = "{\"style\": \"ambient\", \"bpm\": 96, \"drums\": true}"

func Render(ctx context.Context, w io.Writer) error { return page(nil, true).Render(ctx, w) }

const Review = ".title Review\nReview the change to <!project.name>."
const Tool = ".tool play\n.param bpm int Tempo in beats per minute.\nPlay the track."
