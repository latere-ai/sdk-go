// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package latere

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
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

func TestARedirectFromHTTPSToHTTPIsRefusedAndKeepsTheTokenHome(t *testing.T) {
	var got atomic.Value
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.Store(r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer plain.Close()
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+"/v1/x", http.StatusFound)
	}))
	defer api.Close()
	hc := api.Client()
	c, waits := testConfig(t, api, WithHTTPClient(hc))
	err := c.Do(t.Context(), &Request{Method: "GET", Path: "/v1/x"}, nil)
	if err == nil || !strings.Contains(err.Error(), "https to http") {
		t.Fatalf("err = %v, want the refused downgrade", err)
	}
	if v, _ := got.Load().(string); v != "" {
		t.Fatalf("the plain http host was reached with Authorization %q", v)
	}
	if len(*waits) != 0 {
		t.Errorf("a refused redirect was retried")
	}
	if hc.CheckRedirect != nil {
		t.Error("the caller's client was changed")
	}
}

func TestARedirectToAnotherPortDropsTheCredential(t *testing.T) {
	var got atomic.Value
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.Store(r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer other.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/v1/x", http.StatusFound)
	}))
	defer api.Close()
	c, _ := testConfig(t, api)
	if err := c.Do(t.Context(), &Request{Method: "GET", Path: "/v1/x"}, nil); err != nil {
		t.Fatal(err)
	}
	if v, ok := got.Load().(string); !ok || v != "" {
		t.Fatalf("the other port got Authorization %q (reached: %v)", v, ok)
	}
}

func TestARedirectKeepsTheCredentialOnTheSameOriginAndAsksTheCallersCheck(t *testing.T) {
	var auth atomic.Value
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/x" {
			http.Redirect(w, r, srv.URL+"/v1/y", http.StatusFound)
			return
		}
		auth.Store(r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	var asked atomic.Int32
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { asked.Add(1); return nil }}
	c, _ := testConfig(t, srv, WithHTTPClient(hc))
	if err := c.Do(t.Context(), &Request{Method: "GET", Path: "/v1/x"}, nil); err != nil {
		t.Fatal(err)
	}
	if v, _ := auth.Load().(string); v != "Bearer key_test" || asked.Load() != 1 {
		t.Fatalf("Authorization %q after the redirect, caller's check asked %d times", v, asked.Load())
	}
}

func TestTokenExchangesRefuseARedirectFromHTTPSToHTTP(t *testing.T) {
	var reached atomic.Bool
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached.Store(true) }))
	defer plain.Close()
	issuer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+"/token", http.StatusTemporaryRedirect)
	}))
	defer issuer.Close()
	kt, err := NewKeyTokens("pat_x", WithIssuer(issuer.URL))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewConfig(WithBaseURL("https://api.example.com"), WithTokenSource(kt), WithHTTPClient(issuer.Client())); err != nil {
		t.Fatal(err)
	}
	if _, err := kt.Token(t.Context()); err == nil || reached.Load() {
		t.Fatalf("err = %v, the plain host was reached: %v", err, reached.Load())
	}
}

func TestAPathWithADotSegmentIsRefusedUnsent(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer srv.Close()
	c, _ := testConfig(t, srv)
	for _, p := range []string{"/v1/x/..", "/v1/./x", "/v1/x/%2e%2e/y", "/v1/%2E/y", "/v1/.%2e/y", "/v1/%2e./y", "/.."} {
		err := c.Do(t.Context(), &Request{Method: "GET", Path: p}, nil)
		if err == nil || !strings.Contains(err.Error(), "no id may be a dot segment") {
			t.Errorf("%s: err = %v, want a refusal", p, err)
		}
	}
	for _, p := range []string{"/v1/x/...", "/v1/a.b/..c", "/v1/%252e%252e/y"} {
		if err := c.Do(t.Context(), &Request{Method: "GET", Path: p}, nil); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	if calls.Load() != 3 {
		t.Errorf("%d requests arrived, want 3", calls.Load())
	}
}

func TestASecretPathParameterNeverReachesAnError(t *testing.T) {
	const secret = "shr_SECRETTOKEN123"
	path := "/v1/shares/" + secret + "/images"
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "bad") {
			fmt.Fprint(w, "not json")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer bad.Close()
	gone := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	goneURL := gone.URL
	gone.Close() // nothing listens: the call fails on the network

	check := func(name string, err error) {
		t.Helper()
		if err == nil {
			t.Errorf("%s: want an error", name)
			return
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("%s: the error names the secret: %v", name, err)
		}
		var ue *url.Error
		if errors.As(err, &ue) && strings.Contains(ue.URL, secret) {
			t.Errorf("%s: the url.Error names the secret: %v", name, ue.URL)
		}
	}

	c, _ := NewConfig(WithBaseURL(goneURL), WithoutCredentials(), WithMaxRetries(0))
	check("transport failure", c.Do(t.Context(), &Request{Method: "GET", Path: path, SecretPath: []string{secret}}, nil))
	check("unbuildable request", c.Do(t.Context(), &Request{Method: "GET", Path: path + "/%zz", SecretPath: []string{secret}}, nil))
	check("dot segment", c.Do(t.Context(), &Request{Method: "GET", Path: path + "/..", SecretPath: []string{secret}}, nil))
	_, err := c.Open(t.Context(), &Request{Method: "GET", Path: path, SecretPath: []string{secret}})
	check("open", err)

	c, _ = NewConfig(WithBaseURL(bad.URL), WithoutCredentials())
	var out map[string]any
	err = c.Do(t.Context(), &Request{Method: "GET", Path: "/v1/shares/bad" + secret, SecretPath: []string{"bad" + secret}}, &out)
	check("refused answer", err)
	if err != nil && !strings.Contains(err.Error(), "{token}") {
		t.Errorf("the error does not show {token}: %v", err)
	}
}
