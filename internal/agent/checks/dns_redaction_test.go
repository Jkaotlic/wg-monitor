package checks

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent/keenetic"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
	"golang.org/x/net/dns/dnsmessage"
)

var privateTestDoH = (&url.URL{
	Scheme:      "https",
	Host:        "resolver.example:8443",
	User:        url.UserPassword("fakeuser", "fakepassword"),
	Path:        "/fake-path",
	RawQuery:    "key=fake-query%2Bfixture%2f&order=one&order=two",
	Fragment:    "fake-fragment",
	RawFragment: "fake%2Dfragment",
}).String()

type dohTestTransport func(*http.Request) (*http.Response, error)

func (f dohTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type dohTestTimeoutError struct{ error }

func (e dohTestTimeoutError) Timeout() bool   { return true }
func (e dohTestTimeoutError) Temporary() bool { return true }
func (e dohTestTimeoutError) Unwrap() error   { return e.error }

func assertSafeDoHText(t *testing.T, s string) {
	t.Helper()
	for _, private := range []string{"fakeuser", "fakepassword", "fake-path", "fake-query", "fake-fragment", "fake%2Dfragment", "dns="} {
		if strings.Contains(s, private) {
			t.Errorf("output includes private DoH data %q", private)
		}
	}
}

func TestProbeDoHRedactsErrors(t *testing.T) {
	t.Run("transport", func(t *testing.T) {
		client := &http.Client{Transport: dohTestTransport(func(req *http.Request) (*http.Response, error) {
			password, _ := req.URL.User.Password()
			if req.URL.Host != "resolver.example:8443" ||
				req.URL.Path != "/fake-path" ||
				req.URL.User.Username() != "fakeuser" || password != "fakepassword" ||
				req.URL.Fragment != "" || req.URL.RawFragment != "" ||
				!strings.HasPrefix(req.URL.RawQuery, "key=fake-query%2Bfixture%2f&order=one&order=two&dns=") ||
				req.URL.Query().Get("dns") == "" {
				t.Error("probe did not use configured destination and DNS query")
			}
			return nil, dohTestTimeoutError{fmt.Errorf("dial timed out for %s: %w", req.URL, context.DeadlineExceeded)}
		})}
		_, err := ProbeDoH(context.Background(), privateTestDoH, "example.com", client, time.Second)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("transport error lost its timeout classification")
		}
		var httpErr *url.Error
		if !errors.As(err, &httpErr) || !httpErr.Timeout() {
			t.Error("transport error lost its structured timeout classification")
		} else if httpErr.URL != "https://resolver.example:8443/***" {
			t.Error("structured transport error retained the private endpoint")
		}
		assertSafeDoHText(t, err.Error())
		if !strings.Contains(err.Error(), "dial timed out") {
			t.Error("transport error lost its diagnostic context")
		}
	})
	t.Run("malformed endpoint", func(t *testing.T) {
		_, err := ProbeDoH(context.Background(), "https://resolver.example/fake-path/%zz?key=fake-query", "example.com", nil, time.Second)
		if err == nil {
			t.Fatal("expected invalid DoH request")
		}
		assertSafeDoHText(t, err.Error())
	})
	t.Run("read body", func(t *testing.T) {
		client := &http.Client{Transport: dohTestTransport(func(req *http.Request) (*http.Response, error) {
			err := fmt.Errorf("incomplete response from %s: %w", req.URL, io.ErrUnexpectedEOF)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(iotest.ErrReader(err))}, nil
		})}
		_, err := ProbeDoH(context.Background(), privateTestDoH, "example.com", client, time.Second)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatal("body read error lost its classification")
		}
		assertSafeDoHText(t, err.Error())
	})
}

func TestDNSReportsRedactDoH(t *testing.T) {
	ep := keenetic.DNSEndpoint{Type: "doh", URL: privateTestDoH, Zone: "ru"}
	client := &http.Client{Transport: dohTestTransport(func(req *http.Request) (*http.Response, error) {
		query, err := base64.RawURLEncoding.DecodeString(req.URL.Query().Get("dns"))
		if err != nil {
			return nil, err
		}
		var msg dnsmessage.Message
		if err := msg.Unpack(query); err != nil {
			return nil, err
		}
		if msg.Questions[0].Name.String() != "example.com." {
			return nil, errors.New("synthetic transport failure")
		}
		body := buildDoHResponse(t, query, dnsmessage.RCodeSuccess, [4]byte{192, 0, 2, 1}, true)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, nil
	})}
	dns := DNS{
		Endpoints:       []keenetic.DNSEndpoint{ep},
		TestDomain:      "example.com",
		RKNTestDomains:  []string{"other.example"},
		HTTPClient:      client,
		PerProbeTimeout: time.Second,
	}
	dnsRU := DNSRu{
		Endpoints:    endpointsOf(ep),
		PrepareProbe: dns.PrepareProbe,
		LocalProbe: func(context.Context, string, string) error {
			return nil
		},
		ForeignName: "example.com",
	}
	ctx := context.Background()
	for _, check := range []wire.Check{dns.Run(ctx, Deps{}), onlyCheck(t, dnsRU.Run(ctx, Deps{}))} {
		t.Run(check.Name, func(t *testing.T) {
			output, err := json.Marshal(check)
			if err != nil {
				t.Fatal(err)
			}
			assertSafeDoHText(t, string(output))
			wantStatus := "ok"
			if check.Name == "dns_ru" {
				wantStatus = "fail"
			}
			if !strings.Contains(string(output), `"target":"https://resolver.example:8443/***"`) ||
				!strings.Contains(string(output), "synthetic transport failure") ||
				check.Status != wantStatus {
				t.Errorf("DoH report lost endpoint identity or failure details: %s", output)
			}
		})
	}
}

func TestDNSDiscoveryErrorsRedactDoH(t *testing.T) {
	failedDiscovery := func(context.Context) ([]keenetic.DNSEndpoint, error) {
		return nil, fmt.Errorf("could not read upstream %q", privateTestDoH)
	}
	ctx := context.Background()
	dns := DNS{EndpointProvider: failedDiscovery}
	dnsRU := DNSRu{
		Endpoints: endpointsOf(keenetic.DNSEndpoint{Type: "doh", URL: privateTestDoH, Zone: "ru"}),
		Probe:     func(context.Context, keenetic.DNSEndpoint, string) error { return nil },
	}
	_ = onlyCheck(t, dnsRU.Run(ctx, Deps{}))
	dnsRU.Endpoints = failedDiscovery
	for _, check := range []wire.Check{dns.Run(ctx, Deps{}), onlyCheck(t, dnsRU.Run(ctx, Deps{}))} {
		t.Run(check.Name, func(t *testing.T) {
			detail, _ := check.Details["discovery_error"].(string)
			assertSafeDoHText(t, detail)
			if check.Details["unverified"] != true ||
				!strings.Contains(detail, `could not read upstream "https://resolver.example:8443/***"`) {
				t.Error("discovery error lost its diagnostic context")
			}
		})
	}
}
