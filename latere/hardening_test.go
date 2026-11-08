// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package latere

import (
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAHugeRetryAfterIsALongWaitNeverANegativeOne(t *testing.T) {
	now := time.Now()
	for _, v := range []string{"9223372037", "99999999999", "18446744074", "99999999999999999999999"} {
		if d := retryAfter(v, now); d <= DefaultMaxBackoff {
			t.Errorf("Retry-After %s read as %v; want a wait longer than MaxBackoff", v, d)
		}
	}
	if d := retryAfter("-99999999999999999999999", now); d != 0 {
		t.Errorf("a huge negative Retry-After read as %v, want 0", d)
	}
}

func TestTransferTimeDoesNotOverflow(t *testing.T) {
	if d := TransferTime(math.MaxInt64); d <= 0 {
		t.Fatalf("TransferTime(MaxInt64) = %v", d)
	}
	if got, want := TransferTime(16<<20+1), 4*time.Minute; got != want {
		t.Fatalf("TransferTime(16 MiB + 1) = %v, want %v", got, want)
	}
	if got, want := TransferTime(16<<20), 2*time.Minute; got != want {
		t.Fatalf("TransferTime(16 MiB) = %v, want %v", got, want)
	}
}

func TestABaseURLWithABareQuestionMarkOrAnEscapedSlashIsRefused(t *testing.T) {
	for _, raw := range []string{"https://api.example.com?", "https://api.example.com/api?", "https://api.example.com/a%2Fb", "https://api.example.com/a%2fb"} {
		if _, err := NewConfig(WithBaseURL(raw), WithTokenSource(StaticToken("t"))); err == nil || !strings.Contains(err.Error(), "WithBaseURL") {
			t.Errorf("WithBaseURL(%q): err = %v, want a refusal naming WithBaseURL", raw, err)
		}
		if _, err := NewKeyTokens("pat_x", WithIssuer(raw)); err == nil || !strings.Contains(err.Error(), "WithIssuer") {
			t.Errorf("WithIssuer(%q): err = %v, want a refusal naming WithIssuer", raw, err)
		}
	}
}

func TestARequestThatCannotBeBuiltIsNotRetried(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	c, waits := testConfig(t, srv)
	for _, r := range []*Request{
		{Method: "GET", Path: "/v1/%zz"},
		{Method: "GET", Path: "/v1/a\x01b"},
		{Method: "GE T", Path: "/v1/x"},
	} {
		if err := c.Do(t.Context(), r, nil); err == nil {
			t.Errorf("%+v: want an error", r)
		}
	}
	if len(*waits) != 0 {
		t.Fatalf("waited %d times before returning errors no retry can cure", len(*waits))
	}
}

func TestACertificateFailureIsNotRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer srv.Close()
	// The default client does not trust the test server's certificate.
	c, waits := testConfig(t, srv, WithHTTPClient(&http.Client{}))
	if err := c.Do(t.Context(), &Request{Method: "GET", Path: "/v1/x"}, nil); err == nil {
		t.Fatal("want a certificate error")
	}
	if len(*waits) != 0 || calls.Load() != 0 {
		t.Fatalf("waited %d times, %d requests arrived", len(*waits), calls.Load())
	}
}

func TestARefusedRedirectIsNotRetried(t *testing.T) {
	var calls atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Redirect(w, r, srv.URL+"/again", http.StatusFound)
	}))
	defer srv.Close()
	for name, hc := range map[string]*http.Client{
		"too many":       {},
		"caller refuses": {CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("no redirects here") }},
	} {
		calls.Store(0)
		c, waits := testConfig(t, srv, WithHTTPClient(hc))
		if err := c.Do(t.Context(), &Request{Method: "GET", Path: "/v1/x"}, nil); err == nil {
			t.Errorf("%s: want an error", name)
		}
		if len(*waits) != 0 {
			t.Errorf("%s: waited %d times", name, len(*waits))
		}
	}
}
