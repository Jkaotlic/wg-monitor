package tg

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"
)

func TestClientRedactsTokenWithCustomBaseURL(t *testing.T) {
	const (
		token   = "000000:FAKE_TEST_BOT_TOKEN"
		baseURL = "https://telegram-proxy.invalid/prefix/bot"
	)
	ctx := context.Background()
	paths := []struct {
		name        string
		call        func(*Client) error
		buildURLErr bool
		dialNotSent bool
	}{
		{
			name:        "json_method",
			call:        func(c *Client) error { return c.DeleteMessage(ctx, 1, 1) },
			buildURLErr: true,
			dialNotSent: true,
		},
		{
			name: "long_poll",
			call: func(c *Client) error {
				_, err := c.GetUpdates(ctx, 0, 1)
				return err
			},
			buildURLErr: true,
			dialNotSent: true,
		},
		{
			name: "multipart",
			call: func(c *Client) error {
				_, err := c.SendDocument(ctx, 1, nil, "test.txt", []byte("fixture"), "")
				return err
			},
			buildURLErr: true,
		},
		{
			name: "file_download",
			call: func(c *Client) error {
				_, err := c.DownloadFile(ctx, "documents/test.txt")
				return err
			},
		},
	}
	dialErr := &net.OpError{Op: "dial", Net: "tcp", Err: fmt.Errorf(
		"synthetic dial failure for %s%s/synthetic, path token %s",
		baseURL, token, url.QueryEscape(token),
	)}
	for _, path := range paths {
		t.Run(path.name, func(t *testing.T) {
			for _, failure := range []struct {
				name  string
				base  string
				cause error
				want  string
			}{
				{"build", "https://telegram-proxy.invalid/malformed%zz/bot", errors.New("unreachable transport"), "build request"},
				{"dial", baseURL, dialErr, "synthetic dial failure"},
				{"timeout", baseURL, context.DeadlineExceeded, "context deadline exceeded"},
			} {
				t.Run(failure.name, func(t *testing.T) {
					var logs bytes.Buffer
					httpc := &http.Client{Transport: stubTransportErrRoundTripper{err: failure.cause}}
					client := &Client{
						BaseURL: failure.base, Token: token,
						HTTP: httpc, LongPollHTTP: httpc,
						Logger: slog.New(slog.NewJSONHandler(&logs, nil)),
					}
					err := path.call(client)
					if err == nil || !strings.Contains(err.Error(), failure.want) {
						t.Fatal("expected diagnostic for " + failure.name)
					}
					for _, private := range []string{token, url.QueryEscape(token)} {
						if strings.Contains(err.Error(), private) || strings.Contains(logs.String(), private) {
							t.Error("error or warning includes synthetic bot token")
						}
					}
					if !strings.Contains(err.Error(), "***") {
						t.Error("expected a token redaction marker")
					}
					if failure.name != "build" && !strings.Contains(logs.String(), "transport error") {
						t.Error("expected a transport warning")
					}
					if failure.name == "build" && path.buildURLErr {
						var urlErr *url.Error
						if !errors.As(err, &urlErr) || strings.Contains(urlErr.URL, token) {
							t.Error("expected the structured request build error with a safe URL")
						}
					}
					if got := KnownNotSent(err); got != (failure.name == "dial" && path.dialNotSent) {
						t.Errorf("unexpected KnownNotSent classification: %v", got)
					}
				})
			}
		})
	}
}

type stubReadErrRoundTripper struct{ err error }

func (rt stubReadErrRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(iotest.ErrReader(rt.err))}, nil
}

func TestDownloadFileRedactsTokenOnResponseReadError(t *testing.T) {
	const token = "000000:FAKE_TEST_BOT_TOKEN"
	client := &Client{
		BaseURL: "https://telegram-proxy.invalid/prefix/bot",
		Token:   token,
		HTTP: &http.Client{Transport: stubReadErrRoundTripper{
			err: fmt.Errorf("incomplete response for bot %s: %w", token, io.ErrUnexpectedEOF),
		}},
	}
	_, err := client.DownloadFile(context.Background(), "documents/test.txt")
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal("expected original response-read error classification")
	}
	if strings.Contains(err.Error(), token) {
		t.Error("response-read error includes synthetic bot token")
	}
}

type stubResponseRoundTripper struct {
	status int
	body   string
}

func (rt stubResponseRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: rt.status, Body: io.NopCloser(strings.NewReader(rt.body))}, nil
}

func TestClientRedactsBotTokenInProxyResponses(t *testing.T) {
	const (
		token   = "000000:FAKE_TEST_BOT_TOKEN"
		baseURL = "https://telegram-proxy.invalid/prefix/bot"
	)
	reflection := "proxy saw " + baseURL + token + "/synthetic and " + url.QueryEscape(token)
	apiBody, err := json.Marshal(apiResp{
		Description: reflection,
		ErrorCode:   http.StatusTooManyRequests,
		Parameters:  &responseParameters{RetryAfter: 11},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, path := range []struct {
		name       string
		call       func(*Client) error
		retries5xx bool
	}{
		{"json", func(c *Client) error { return c.DeleteMessage(ctx, 1, 1) }, true},
		{"multipart", func(c *Client) error {
			_, err := c.SendDocument(ctx, 1, nil, "test.txt", []byte("fixture"), "")
			return err
		}, false},
	} {
		t.Run(path.name, func(t *testing.T) {
			for _, response := range []struct {
				name string
				stub stubResponseRoundTripper
			}{
				{"malformed", stubResponseRoundTripper{status: http.StatusBadGateway, body: "<html>" + reflection + "</html>"}},
				{"api_error", stubResponseRoundTripper{status: http.StatusTooManyRequests, body: string(apiBody)}},
			} {
				t.Run(response.name, func(t *testing.T) {
					var logs bytes.Buffer
					client := &Client{
						BaseURL: baseURL, Token: token,
						HTTP:   &http.Client{Transport: response.stub},
						Logger: slog.New(slog.NewJSONHandler(&logs, nil)),
					}
					err := path.call(client)
					if err == nil {
						t.Fatal("expected a proxy response error")
					}
					if !strings.Contains(err.Error(), "proxy saw "+baseURL+"***/synthetic and ***") {
						t.Error("expected sanitized proxy error context")
					}
					var apiErr *APIError
					switch response.name {
					case "malformed":
						if errors.As(err, &apiErr) || KnownNotSent(err) != path.retries5xx {
							t.Error("malformed response changed delivery classification")
						}
					case "api_error":
						delay, rateLimited := RateLimitDelay(err)
						if !errors.As(err, &apiErr) || !KnownNotSent(err) || !rateLimited || delay.Seconds() != 11 {
							t.Fatal("proxy API error changed type, delivery classification or retry-after")
						}
						if !strings.Contains(logs.String(), "proxy saw "+baseURL+"***/synthetic and ***") {
							t.Error("expected sanitized API error context in warning")
						}
					}
					for _, private := range []string{token, url.QueryEscape(token)} {
						if strings.Contains(err.Error(), private) || strings.Contains(logs.String(), private) {
							t.Error("response error or warning includes synthetic bot token")
						}
					}
				})
			}
		})
	}
}
