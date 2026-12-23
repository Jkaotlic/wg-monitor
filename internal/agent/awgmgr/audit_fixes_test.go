package awgmgr

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestParseHRNeoIPList_StopsOnBlankAndCommentHeader(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ip.list")
	content := "## Active\n/HydraRoute\n198.51.100.0/24\n\n#/HydraRoute\n203.0.113.0/24\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	groups, err := parseHRNeoIPList(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || len(groups[0].entries) != 1 || groups[0].entries[0] != "198.51.100.0/24" {
		t.Fatalf("groups = %+v, want only 198.51.100.0/24", groups)
	}

	content2 := "## Active\n/HydraRoute\n198.51.100.1\n#/Other\n192.0.2.1\n"
	if err := os.WriteFile(path, []byte(content2), 0o600); err != nil {
		t.Fatal(err)
	}
	groups2, err := parseHRNeoIPList(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups2) != 1 || len(groups2[0].entries) != 1 || groups2[0].entries[0] != "198.51.100.1" {
		t.Fatalf("groups2 = %+v, want only 198.51.100.1", groups2)
	}
}

func TestParseHRNeoDomainConf_MultiTargetTakesFirst(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "domain.conf")
	if err := os.WriteFile(path, []byte("## Test\nexample.com/HydraRoute,HydraRoutev6\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	routes, err := parseHRNeoDomainConf(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 1 || routes[0].HRPolicyName != "HydraRoute" {
		t.Fatalf("routes = %+v, want HRPolicyName=HydraRoute", routes)
	}
}

func TestPresets_EmptyObjectListSucceeds(t *testing.T) {
	for _, body := range []string{
		`{"success":true,"data":{"presets":[]}}`,
		`{"success":true,"data":[]}`,
		`{"success":true,"data":null}`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		got, err := New(srv.URL).Presets(context.Background())
		srv.Close()
		if err != nil {
			t.Fatalf("body=%s err=%v", body, err)
		}
		if len(got) != 0 {
			t.Fatalf("body=%s got=%+v, want empty", body, got)
		}
	}
}
