package checks

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent/redact"
	"golang.org/x/net/dns/dnsmessage"
)

// ProbeDoH issues an A-query for `domain` against the DoH endpoint at `endpoint`
// using RFC 8484 binary `application/dns-message` over HTTP GET (?dns=<base64url>).
// Returns the answer A-record IPs as strings. Errors on non-2xx, non-success
// rcode, parse failure, or zero A answers.
//
// RFC 8484 chosen over the older Cloudflare/Google JSON syntax because it is
// the canonical DoH protocol and is the only one supported by self-hosted
// resolvers like AdGuard Home, Pi-hole, and dnscrypt-proxy.
func ProbeDoH(ctx context.Context, endpoint, domain string, client *http.Client, timeout time.Duration) ([]string, error) {
	if client == nil {
		client = http.DefaultClient
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	name, err := dnsmessage.NewName(dnsFQDN(domain))
	if err != nil {
		return nil, fmt.Errorf("dns name %q: %w", domain, err)
	}
	var idBuf [2]byte
	_, _ = rand.Read(idBuf[:])
	id := binary.BigEndian.Uint16(idBuf[:])
	q := dnsmessage.Message{
		Header: dnsmessage.Header{ID: id, RecursionDesired: true},
		Questions: []dnsmessage.Question{{
			Name:  name,
			Type:  dnsmessage.TypeA,
			Class: dnsmessage.ClassINET,
		}},
	}
	pkt, err := q.Pack()
	if err != nil {
		return nil, fmt.Errorf("pack query: %w", err)
	}
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, endpoint, nil)
	if err != nil {
		// URL parse errors can echo the original endpoint and invalid parts of it.
		return nil, errors.New("doh request: invalid endpoint URL")
	}
	// Preserve the original query parameters and their encoding.
	if req.URL.RawQuery != "" {
		req.URL.RawQuery += "&"
	}
	req.URL.RawQuery += "dns=" + base64.RawURLEncoding.EncodeToString(pkt)
	req.URL.Fragment = ""
	req.URL.RawFragment = ""
	req.Header.Set("Accept", "application/dns-message")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("doh: %w", redactDoHError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return nil, fmt.Errorf("doh: status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return nil, fmt.Errorf("doh: read body: %w", redactDoHError(err))
	}
	var msg dnsmessage.Message
	if err := msg.Unpack(body); err != nil {
		return nil, fmt.Errorf("doh: unpack: %w", err)
	}
	if msg.Header.RCode != dnsmessage.RCodeSuccess {
		return nil, &DNSReplyError{Prefix: "doh: ", RCode: msg.Header.RCode}
	}
	var out []string
	for _, rr := range msg.Answers {
		if a, ok := rr.Body.(*dnsmessage.AResource); ok {
			out = append(out, net.IP(a.A[:]).String())
		}
	}
	if len(out) == 0 {
		return nil, &DNSReplyError{Prefix: "doh: ", NoAnswer: true}
	}
	return out, nil
}

// redactDoHError keeps errors.Is/errors.As useful for transport errors.
func redactDoHError(err error) error {
	if e, ok := err.(*url.Error); ok {
		return &url.Error{Op: e.Op, URL: redact.DoHURL(e.URL), Err: redactDoHError(e.Err)}
	}
	original := err.Error()
	if safe := redact.DoHText(original); safe != original {
		if networkErr, ok := err.(net.Error); ok {
			return dohNetworkError{networkError: networkErr, text: safe}
		}
		return dohError{cause: err, text: safe}
	}
	return err
}

type dohError struct {
	cause error
	text  string
}

func (e dohError) Error() string { return e.text }
func (e dohError) Unwrap() error { return e.cause }

type networkError = net.Error

type dohNetworkError struct {
	networkError
	text string
}

func (e dohNetworkError) Error() string { return e.text }
func (e dohNetworkError) Unwrap() error { return e.networkError }

// dnsFQDN normalizes a domain to a fully-qualified form ("example.com.")
// expected by dnsmessage.NewName.
func dnsFQDN(d string) string {
	if strings.HasSuffix(d, ".") {
		return d
	}
	return d + "."
}
