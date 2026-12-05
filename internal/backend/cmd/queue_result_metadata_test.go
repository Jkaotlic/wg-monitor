package cmd

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

func TestQueueCommandByIDRetainsOnlyResultAuthorizationMetadata(t *testing.T) {
	tests := []struct {
		name   string
		action string
		target string
		want   string
	}{
		{name: "start", action: "service_restart", target: "hrneo_start", want: "hrneo_start"},
		{name: "stop", action: "service_restart", target: "hrneo_stop", want: "hrneo_stop"},
		{name: "ordinary restart", action: "service_restart", target: "hrneo"},
		{name: "other action", action: "diag_now", target: "hrneo_stop"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q := New()
				const userID, id = 7, "tracked"
				issueCommandForTest(t, q, userID, wire.Command{
					ID:     id,
					Action: tt.action,
					Args:   map[string]any{"name": tt.target, "extra": "discard me"},
				})
				time.Sleep(time.Second)
				if err := q.RecordResult(userID, wire.CommandResult{ID: id, Status: "ok"}); err != nil {
					t.Fatal(err)
				}
				q.Sweep(500 * time.Millisecond)

				c, ok := q.CommandByID(userID, id)
				if !ok || c.ID != id || c.Action != tt.action {
					t.Fatalf("command identity after Sweep = %q, %q, %v", c.ID, c.Action, ok)
				}
				if tt.want == "" {
					if len(c.Args) != 0 {
						t.Fatal("unexpected argument metadata after Sweep")
					}
					return
				}
				if len(c.Args) != 1 || c.Args["name"] != tt.want {
					t.Fatalf("expected only the role-sensitive name %q after Sweep", tt.want)
				}
				c.Args["name"] = "changed"
				again, _ := q.CommandByID(userID, id)
				if again.Args["name"] != tt.want {
					t.Fatal("returned arguments share storage with the recorded result metadata")
				}
			})
		})
	}
}
