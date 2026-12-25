package dockerutil

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestQueryEngine(t *testing.T) {
	refused := errors.New("connection refused")
	answerAfter := func(d time.Duration, answer error) func(context.Context) error {
		return func(ctx context.Context) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(d):
				return answer
			}
		}
	}
	for _, tt := range []struct {
		name     string
		answers  []func(context.Context) error
		cancelAt time.Duration
		want     error
		took     time.Duration
	}{
		{"slow answer", []func(context.Context) error{answerAfter(9*time.Second, nil)}, 0, nil, 9 * time.Second},
		{"second attempt answers", []func(context.Context) error{answerAfter(time.Hour, nil), answerAfter(0, nil)}, 0, nil, 21 * time.Second},
		{"an error is an answer", []func(context.Context) error{answerAfter(0, refused)}, 0, refused, 0},
		{"never answers", []func(context.Context) error{answerAfter(time.Hour, nil), answerAfter(time.Hour, nil), answerAfter(time.Hour, nil)}, 0, context.DeadlineExceeded, 62 * time.Second},
		{"cancelled while asking", []func(context.Context) error{answerAfter(time.Hour, nil)}, 3 * time.Second, context.Canceled, 3 * time.Second},
		{"cancelled between attempts", []func(context.Context) error{answerAfter(time.Hour, nil)}, 20500 * time.Millisecond, context.Canceled, 20500 * time.Millisecond},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tt.cancelAt > 0 {
					time.AfterFunc(tt.cancelAt, cancel)
				}
				start, calls := time.Now(), 0
				err := QueryEngine(ctx, "inspect", func(ctx context.Context) error {
					calls++
					return tt.answers[calls-1](ctx)
				})
				if !errors.Is(err, tt.want) || time.Since(start) != tt.took || calls != len(tt.answers) {
					t.Fatalf("err=%v after %s in %d calls", err, time.Since(start), calls)
				}
				if tt.want == context.DeadlineExceeded && (!errors.Is(err, ErrEngineSilent) || !strings.Contains(err.Error(), "did not answer after 3 attempts")) {
					t.Fatalf("unclear error: %v", err)
				}
			})
		})
	}
}
