package afmodel

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/omniaura/agentflow/runtime/afagent"
)

func TestFallbackIf(t *testing.T) {
	primary := &scripted{name: "primary", results: []error{status(400)}}
	secondary := &scripted{name: "secondary"}
	// Always fall back on non-cancel errors.
	m := FallbackIf(func(error) bool { return true }, primary, secondary)
	resp, err := m.Complete(context.Background(), afagent.Request{})
	if err != nil || resp.Message.Content != "secondary" || primary.calls != 1 || secondary.calls != 1 {
		t.Fatalf("resp=%+v err=%v calls=(%d,%d)", resp, err, primary.calls, secondary.calls)
	}

	// Never falls back after a tool-call delta was streamed.
	toolStreamer := afagent.ModelFunc(func(_ context.Context, req afagent.Request) (afagent.Response, error) {
		if req.OnToolCallDelta != nil {
			req.OnToolCallDelta("c1", "search", `{}`)
		}
		return afagent.Response{}, status(503)
	})
	secondary2 := &scripted{name: "secondary2"}
	m2 := FallbackIf(func(error) bool { return true }, toolStreamer, secondary2)
	if _, err := m2.Complete(context.Background(), afagent.Request{OnToolCallDelta: func(string, string, string) {}}); err == nil || secondary2.calls != 0 {
		t.Fatalf("fell back after streaming tool call delta: err=%v calls=%d", err, secondary2.calls)
	}

	// Never falls back when caller context is canceled.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	primary3 := &scripted{name: "p3", results: []error{context.Canceled}}
	secondary3 := &scripted{name: "s3"}
	m3 := FallbackIf(func(error) bool { return true }, primary3, secondary3)
	if _, err := m3.Complete(ctx, afagent.Request{}); !errors.Is(err, context.Canceled) || secondary3.calls != 0 {
		t.Fatalf("fell back after cancel: err=%v calls=%d", err, secondary3.calls)
	}
}

func TestWatchdog(t *testing.T) {
	t.Run("first chunk timeout", func(t *testing.T) {
		slow := afagent.ModelFunc(func(ctx context.Context, _ afagent.Request) (afagent.Response, error) {
			<-ctx.Done()
			return afagent.Response{}, ctx.Err()
		})
		m := Watchdog(slow, 25*time.Millisecond, time.Second)
		_, err := m.Complete(context.Background(), afagent.Request{OnText: func(string) {}})
		if !errors.Is(err, ErrFirstChunkTimeout) || !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want ErrFirstChunkTimeout + context.Canceled", err)
		}
	})

	t.Run("stall timeout after first chunk", func(t *testing.T) {
		staller := afagent.ModelFunc(func(ctx context.Context, req afagent.Request) (afagent.Response, error) {
			req.OnText("hi")
			<-ctx.Done()
			return afagent.Response{Message: afagent.Message{Content: "hi"}}, ctx.Err()
		})
		m := Watchdog(staller, time.Second, 25*time.Millisecond)
		resp, err := m.Complete(context.Background(), afagent.Request{OnText: func(string) {}})
		if !errors.Is(err, ErrStreamStall) || !errors.Is(err, context.Canceled) || resp.Message.Content != "hi" {
			t.Fatalf("resp=%+v err=%v, want ErrStreamStall + context.Canceled", resp, err)
		}
	})

	t.Run("first chunk timeout is transient for Fallback", func(t *testing.T) {
		slow := afagent.ModelFunc(func(ctx context.Context, _ afagent.Request) (afagent.Response, error) {
			<-ctx.Done()
			return afagent.Response{}, ctx.Err()
		})
		secondary := &scripted{name: "fallback-ok"}
		m := Fallback(Watchdog(slow, 20*time.Millisecond, time.Second), secondary)
		resp, err := m.Complete(context.Background(), afagent.Request{OnText: func(string) {}})
		if err != nil || resp.Message.Content != "fallback-ok" || secondary.calls != 1 {
			t.Fatalf("resp=%+v err=%v secondary.calls=%d", resp, err, secondary.calls)
		}
	})

	t.Run("non-streaming request bypasses watchdog", func(t *testing.T) {
		nonStreaming := afagent.ModelFunc(func(_ context.Context, _ afagent.Request) (afagent.Response, error) {
			time.Sleep(40 * time.Millisecond)
			return afagent.Response{Message: afagent.Message{Content: "ok"}}, nil
		})
		m := Watchdog(nonStreaming, 10*time.Millisecond, 10*time.Millisecond)
		resp, err := m.Complete(context.Background(), afagent.Request{})
		if err != nil || resp.Message.Content != "ok" {
			t.Fatalf("non-streaming request was canceled: resp=%+v err=%v", resp, err)
		}
	})

	t.Run("active stream completes", func(t *testing.T) {
		okModel := afagent.ModelFunc(func(_ context.Context, req afagent.Request) (afagent.Response, error) {
			for range 3 {
				time.Sleep(10 * time.Millisecond)
				req.OnText("a")
			}
			return afagent.Response{Message: afagent.Message{Content: "aaa"}}, nil
		})
		m := Watchdog(okModel, 100*time.Millisecond, 100*time.Millisecond)
		resp, err := m.Complete(context.Background(), afagent.Request{OnText: func(string) {}})
		if err != nil || resp.Message.Content != "aaa" {
			t.Fatalf("resp=%+v err=%v", resp, err)
		}
	})
}
