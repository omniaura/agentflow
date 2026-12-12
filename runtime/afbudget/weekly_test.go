package afbudget

import (
	"math"
	"testing"
	"time"
)

func TestReservation(t *testing.T) {
	now := time.Date(2027, 1, 3, 18, 59, 59, 0, time.FixedZone("EST", -5*3600))
	r, err := (Weekly{500}).Reserve(now, 55555)
	if err != nil || r.Week != "2026-W53" || r.InferenceMillicents != 444445 {
		t.Fatal(r, err)
	}
	if n, err := r.Credits(10000); err != nil || n != 44444 {
		t.Fatal(n, err)
	}
	next, err := (Weekly{500}).Reserve(now.Add(time.Second), 0)
	if err != nil || next.Week != "2027-W01" {
		t.Fatal(next, err)
	}
}

func TestRefuseInvalidBudgets(t *testing.T) {
	for _, tc := range []struct{ cents, compute int64 }{{0, 0}, {-1, 1}, {math.MaxInt64, 1}, {1, -1}, {1, 1000}, {1, 1001}} {
		if _, err := (Weekly{tc.cents}).Reserve(time.Now(), tc.compute); err == nil {
			t.Fatal(tc)
		}
	}
	if _, err := (Weekly{1}).Reserve(time.Time{}, 0); err == nil {
		t.Fatal("zero time")
	}
	for _, rate := range []int64{-1, 0, 1, math.MaxInt64} {
		if _, err := (Reservation{InferenceMillicents: 2}).Credits(rate); err == nil {
			t.Fatal(rate)
		}
	}
}
