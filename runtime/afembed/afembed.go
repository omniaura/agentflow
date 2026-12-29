// Package afembed turns texts into vectors with an embedding model.
//
// Most embedding models expect a search question and a stored text to be
// written differently: a prefix, or a task name. Vectors from two models, or
// from one model cut to two lengths, can't be compared, although nothing
// fails when they are. The package takes care of both. A Model knows how its
// questions and documents are written, every result is checked, cut and
// normalized, and Model.Space names the vectors that belong together, to be
// stored beside them.
//
// OpenAI calls any server with an OpenAI-compatible /embeddings route
// (llama.cpp, vLLM and most hosts). Google calls Gemini's embedContent route.
//
// Errors never contain the texts, nor what the server answered, because a
// server may repeat the input in its error.
package afembed

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Role says what a text is for.
type Role uint8

const (
	// Document is a stored text that is searched.
	Document Role = iota
	// Query is a question or search text.
	Query
)

// Model describes an embedding model and the vectors wanted from it.
type Model struct {
	// ID names the model in Space. It must not change while vectors are kept,
	// also when another host serves the model under another name.
	ID string
	// Dims is the length of the vectors. Longer ones are cut to it, which only
	// makes sense for models trained for that (Matryoshka).
	Dims int
	// QueryPrefix and DocumentPrefix are put before the text.
	QueryPrefix, DocumentPrefix string
}

// EmbeddingGemma2 is google/embeddinggemma-2 with the search prompts of its
// model card. It was trained for 768, 512, 256 and 128 dimensions.
func EmbeddingGemma2(dims int) Model {
	return Model{ID: "embeddinggemma-2", Dims: dims, QueryPrefix: "task: search result | query: ", DocumentPrefix: "title: none | text: "}
}

// GeminiEmbedding2 is Google's hosted gemini-embedding-2, which takes the same
// prompts.
func GeminiEmbedding2(dims int) Model {
	return Model{ID: "gemini-embedding-2", Dims: dims, QueryPrefix: "task: search result | query: ", DocumentPrefix: "title: none | text: "}
}

// Space names the vectors that can be compared with each other. Store it with
// every vector and compare only vectors with an equal Space.
func (m Model) Space() string { return m.ID + "/" + strconv.Itoa(m.Dims) }

// Text is the text as the model wants it.
func (m Model) Text(role Role, text string) string {
	if role == Query {
		return m.QueryPrefix + text
	}
	return m.DocumentPrefix + text
}

// Result holds one vector of length 1 per text, in the order of the texts.
type Result struct {
	Vectors [][]float32
	// Tokens is what the server says it read, 0 when it doesn't say.
	Tokens int
}

// Embedder makes vectors. It is safe for concurrent use.
type Embedder interface {
	Model() Model
	Embed(ctx context.Context, role Role, texts []string) (Result, error)
}

var (
	// ErrEmptyText is returned before anything is sent.
	ErrEmptyText = errors.New("afembed: a text is empty")
	// ErrBadAnswer means that the server answered with something that is not one
	// usable vector per text. Such vectors must not be stored.
	ErrBadAnswer = errors.New("afembed: unusable answer")
)

// StatusError is an answer with an HTTP status other than 2xx.
type StatusError struct {
	Status int
	// RetryAfter is the wait the server asked for, 0 if it named none.
	RetryAfter time.Duration
}

func (e *StatusError) Error() string {
	return "afembed: the server answered with status " + strconv.Itoa(e.Status)
}

// Temporary reports whether the same request may work later.
func (e *StatusError) Temporary() bool {
	return e.Status == 408 || e.Status == 429 || e.Status >= 500
}

func (m Model) check(texts []string) error {
	if m.ID == "" || m.Dims <= 0 {
		return errors.New("afembed: the model needs an ID and Dims")
	}
	for _, t := range texts {
		if strings.TrimSpace(t) == "" {
			return ErrEmptyText
		}
	}
	return nil
}

// fit cuts v to the model's length and scales it to length 1.
func (m Model) fit(v []float32) ([]float32, error) {
	if len(v) < m.Dims {
		return nil, fmt.Errorf("%w: a vector has %d dimensions instead of %d", ErrBadAnswer, len(v), m.Dims)
	}
	out := make([]float32, m.Dims)
	copy(out, v)
	var sum float64
	for _, x := range out {
		sum += float64(x) * float64(x)
	}
	if sum == 0 || math.IsNaN(sum) || math.IsInf(sum, 0) {
		return nil, fmt.Errorf("%w: a vector is zero or not a number", ErrBadAnswer)
	}
	n := math.Sqrt(sum)
	for i := range out {
		out[i] = float32(float64(out[i]) / n)
	}
	return out, nil
}
