package actions

import (
	"context"
	"strings"
	"testing"

	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

func TestServiceRestartHRDNS(t *testing.T) {
	var calls []string
	r := &Runner{
		Exec: func(_ context.Context, name string, args ...string) ([]byte, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return []byte("ok\n"), nil
		},
	}
	res := r.Execute(context.Background(), wire.Command{
		ID:     "hrdns-1",
		Action: "service_restart",
		Args:   map[string]any{"name": "hrdns"},
	})
	if res.Status != "ok" {
		t.Fatalf("status=%s out=%s", res.Status, res.Output)
	}
	if len(calls) != 1 || calls[0] != "/opt/etc/init.d/S09hrdns restart" {
		t.Fatalf("calls=%v", calls)
	}
}
