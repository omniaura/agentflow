package aftool_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/omniaura/agentflow/runtime/aftool"
)

func ExampleDef_RunOnDevice() {
	tool := aftool.Def[struct{}]{Name: "local_check", Shape: aftool.Shape{Kind: aftool.Object}}
	action := aftool.DeviceAction{Account: "demo", ID: "one", Tool: tool.Name, Arguments: "{}", Expires: time.Now().Add(time.Minute)}
	fmt.Println(tool.RunOnDevice(context.Background(), "demo", action, nil))
	// Output: waiting_for_device
}

func TestDeviceAction(t *testing.T) {
	ctx := context.Background()
	action := aftool.DeviceAction{Account: "one", ID: "run", Tool: def.Name, Arguments: `{"view":"plans"}`, Expires: time.Now().Add(time.Minute)}
	var claimed atomic.Bool
	var runs atomic.Int32
	runner := &aftool.DeviceRunner[args]{
		Approve: func(_ context.Context, a aftool.DeviceAction) bool { return a == action },
		Claim: func(_ context.Context, a aftool.DeviceAction) bool {
			return a == action && claimed.CompareAndSwap(false, true)
		},
		Execute: func(_ context.Context, a args) error {
			runs.Add(1)
			if a.View != "plans" {
				t.Error("incorrect arguments")
			}
			return errors.New("private detail")
		},
	}
	for _, change := range []func(*aftool.DeviceAction){
		func(a *aftool.DeviceAction) { a.Account = "two" },
		func(a *aftool.DeviceAction) { a.ID = "" },
		func(a *aftool.DeviceAction) { a.Tool = "other" },
		func(a *aftool.DeviceAction) { a.Arguments = `{"view":"overview"}` },
		func(a *aftool.DeviceAction) { a.Arguments = "invalid" },
	} {
		a := action
		change(&a)
		if got := def.RunOnDevice(ctx, "one", a, runner); got != aftool.DeviceRejected {
			t.Fatal(got)
		}
	}
	expired := action
	expired.Expires = time.Unix(1, 0)
	if got := def.RunOnDevice(ctx, "one", expired, nil); got != aftool.DeviceExpired {
		t.Fatal(got)
	}
	if got := def.RunOnDevice(ctx, "one", action, nil); got != aftool.DeviceWaiting || claimed.Load() {
		t.Fatal(got)
	}
	var wg sync.WaitGroup
	results := make(chan aftool.DeviceResult, 2)
	for range 2 {
		wg.Go(func() { results <- def.RunOnDevice(ctx, "one", action, runner) })
	}
	wg.Wait()
	seen := map[aftool.DeviceResult]bool{<-results: true, <-results: true}
	if runs.Load() != 1 || !seen[aftool.DeviceFailed] || !seen[aftool.DeviceClaimLost] {
		t.Fatal(seen)
	}
}

func TestDeviceDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := aftool.DeviceAction{Account: "one", ID: "run", Tool: def.Name, Arguments: `{"view":"plans"}`, Expires: time.Now().Add(time.Minute)}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if got := def.RunOnDevice(ctx, "one", a, nil); got != aftool.DeviceCanceled {
			t.Fatal(got)
		}
		ctx, cancel = context.WithCancel(t.Context())
		defer cancel()
		r := &aftool.DeviceRunner[args]{
			Approve: func(context.Context, aftool.DeviceAction) bool { cancel(); return true },
			Claim:   func(ctx context.Context, _ aftool.DeviceAction) bool { <-ctx.Done(); return false },
			Execute: func(context.Context, args) error { t.Fatal("unexpected execution"); return nil },
		}
		if got := def.RunOnDevice(ctx, "one", a, r); got != aftool.DeviceCanceled {
			t.Fatal(got)
		}
		r.Approve = func(context.Context, aftool.DeviceAction) bool { return true }
		if got := def.RunOnDevice(t.Context(), "one", a, r); got != aftool.DeviceExpired {
			t.Fatal(got)
		}
	})
}

func TestDeviceStoppedAfterClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, want := range []aftool.DeviceResult{aftool.DeviceCanceled, aftool.DeviceExpired} {
			ctx, cancel := context.WithCancel(t.Context())
			a := aftool.DeviceAction{Account: "one", ID: "test", Tool: def.Name, Arguments: `{"view":"plans"}`, Expires: time.Now().Add(time.Minute)}
			r := &aftool.DeviceRunner[args]{
				Approve: func(context.Context, aftool.DeviceAction) bool { return true },
				Claim: func(ctx context.Context, _ aftool.DeviceAction) bool {
					if want == aftool.DeviceCanceled {
						cancel()
					} else {
						<-ctx.Done()
					}
					return true
				},
				Execute: func(context.Context, args) error { t.Fatal("unexpected execution"); return nil },
			}
			got := def.RunOnDevice(ctx, "one", a, r)
			cancel()
			if got != want {
				t.Fatalf("got %s want %s", got, want)
			}
		}
	})
}
