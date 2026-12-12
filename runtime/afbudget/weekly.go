// Package afbudget defines a portable weekly allowance for workflow runners.
// Hosts authenticate the workflow, atomically claim the window and enforce the
// returned allowance on their inference gateway. This package holds no secrets.
package afbudget

import (
	"errors"
	"fmt"
	"math"
	"time"
)

// Weekly reserves an entire UTC week for one job, including its compute.
// All values are integral. One cent is 1,000 millicents.
type Weekly struct {
	LimitCents int64 `json:"weekly_limit_cents"`
}

// Reservation gives the window and the inference allowance left after compute.
// A durable store must admit at most one job per (workflow ID, Week), independent
// of a changed budget, step, funding source or run ID. Refuse redispatch once
// execution is claimed, even after a failed or cancelled attempt.
type Reservation struct {
	Week                string
	InferenceMillicents int64
}

// Reserve calculates an allowance without performing a storage write.
func (w Weekly) Reserve(now time.Time, computeMillicents int64) (Reservation, error) {
	if now.IsZero() || w.LimitCents <= 0 || w.LimitCents > math.MaxInt64/1000 || computeMillicents < 0 {
		return Reservation{}, errors.New("invalid weekly allowance")
	}
	balance := w.LimitCents*1000 - computeMillicents
	if balance <= 0 {
		return Reservation{}, errors.New("weekly allowance exhausted by compute")
	}
	year, week := now.UTC().ISOWeek()
	return Reservation{Week: fmt.Sprintf("%04d-W%02d", year, week), InferenceMillicents: balance}, nil
}

// Credits rounds down so a fractional unit never increases the allowance.
func (r Reservation) Credits(perDollar int64) (int64, error) {
	if perDollar <= 0 || r.InferenceMillicents <= 0 || r.InferenceMillicents > math.MaxInt64/perDollar {
		return 0, errors.New("invalid credit conversion")
	}
	n := r.InferenceMillicents * perDollar / 100000
	if n == 0 {
		return 0, errors.New("allowance smaller than one credit")
	}
	return n, nil
}
