package cmd

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestQueueCancellationBetweenCheckAndWait(t *testing.T) {
	tests := []struct {
		name        string
		cancelAfter int
		wait        func(*Queue, context.Context) bool
	}{
		{
			name:        "dequeue",
			cancelAfter: 2,
			wait: func(q *Queue, ctx context.Context) bool {
				_, ok := q.Dequeue(ctx, 1, time.Hour)
				return ok
			},
		},
		{
			name:        "await result",
			cancelAfter: 1,
			wait: func(q *Queue, ctx context.Context) bool {
				_, ok := q.AwaitResult(ctx, 1, "other", time.Hour)
				return ok
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q := New()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				cancelled := make(chan struct{})
				ctxAtWait := &cancelAfterErrCheck{
					Context:   ctx,
					cancel:    cancel,
					cancelled: cancelled,
					remaining: tt.cancelAfter,
				}
				done := make(chan bool, 1)
				go func() { done <- tt.wait(q, ctxAtWait) }()
				<-cancelled
				synctest.Wait()
				select {
				case ok := <-done:
					if ok {
						t.Error("empty, cancelled wait returned success")
					}
				default:
					// Release the blocked waiter before reporting the failure.
					if err := q.Enqueue(2, mkCmd("wake", "diag_now")); err != nil {
						t.Fatal(err)
					}
					<-done
					t.Fatal("cancellation was lost between observing ctx.Err and blocking")
				}
			})
		})
	}
}

type cancelAfterErrCheck struct {
	context.Context
	cancel    context.CancelFunc
	cancelled chan struct{}
	remaining int
}

func (c *cancelAfterErrCheck) Err() error {
	err := c.Context.Err()
	c.remaining--
	if c.remaining == 0 {
		c.cancel()
		// Let any cancellation notifier finish before returning the previous
		// Err value to the queue. The ordering is independent of wall time.
		synctest.Wait()
		close(c.cancelled)
	}
	return err
}
