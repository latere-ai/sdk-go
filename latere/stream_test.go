// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package latere

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"latere.ai/x/sdk-go/internal/sse"
)

func TestItemsFetchesPagesAsNeeded(t *testing.T) {
	pages := map[string]*Page[int]{
		"":   {Items: []int{1, 2}, NextCursor: "c2"},
		"c2": {Items: []int{}, NextCursor: "c3"},
		"c3": {Items: []int{3}},
	}
	var fetched []string
	fetch := func(_ context.Context, cursor string) (*Page[int], error) {
		fetched = append(fetched, cursor)
		return pages[cursor], nil
	}
	var got []int
	for v, err := range Items(t.Context(), fetch) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, v)
	}
	if fmt.Sprint(got) != "[1 2 3]" || fmt.Sprint(fetched) != "[ c2 c3]" {
		t.Errorf("got %v from pages %q", got, fetched)
	}
	fetched = nil
	for v := range Items(t.Context(), fetch) {
		if v == 1 {
			break
		}
	}
	if len(fetched) != 1 {
		t.Errorf("a loop that stopped at once fetched %q", fetched)
	}
}

func TestItemsYieldsTheErrorOnce(t *testing.T) {
	boom := errors.New("down")
	n := 0
	for _, err := range Items(t.Context(), func(context.Context, string) (*Page[int], error) { return nil, boom }) {
		n++
		if !errors.Is(err, boom) {
			t.Errorf("yielded %v", err)
		}
	}
	if n != 1 {
		t.Errorf("yielded %d times, want 1", n)
	}
	repeat := func(context.Context, string) (*Page[int], error) {
		return &Page[int]{Items: []int{1}, NextCursor: "same"}, nil
	}
	count := 0
	for range Items(t.Context(), repeat) {
		count++
		if count > 5 {
			t.Fatal("a cursor that repeats loops forever")
		}
	}
}

// eventServer serves a stream of numbered frames that drops after every
// two frames until the last, and records each connection's Last-Event-ID.
func eventServer(t *testing.T, total int) (*httptest.Server, *[]string) {
	t.Helper()
	var resumes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("Accept = %q", r.Header.Get("Accept"))
		}
		last := r.Header.Get("Last-Event-ID")
		resumes = append(resumes, last)
		from := 1
		if last != "" {
			n, err := strconv.Atoi(last)
			if err != nil {
				t.Fatal(err)
			}
			from = n + 1
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, ": keepalive\n\n")
		for i := from; i <= total && i < from+2; i++ {
			kind := "tick"
			if i == total {
				kind = "end"
			}
			fmt.Fprintf(w, "id: %d\nevent: %s\ndata: {\"n\":%d}\n\n", i, kind, i)
			fmt.Fprint(w, "event: delta\ndata: {}\n\n")
		}
		// Returning closes the connection, which the client reads as a drop
		// unless the last frame was the end.
	}))
	return srv, &resumes
}

func TestStreamResumesAfterADrop(t *testing.T) {
	srv, resumes := eventServer(t, 5)
	defer srv.Close()
	c, waits := testConfig(t, srv)
	var ids []string
	for f, err := range c.Stream(t.Context(), &Request{Method: http.MethodGet, Path: "/v1/stream"}, func(f Frame) bool { return f.Event == "end" }) {
		if err != nil {
			t.Fatal(err)
		}
		if f.ID != "" {
			ids = append(ids, f.ID)
		}
	}
	if strings.Join(ids, ",") != "1,2,3,4,5" {
		t.Errorf("frames %v, want each once in order", ids)
	}
	if strings.Join(*resumes, ",") != ",2,4" {
		t.Errorf("connections resumed after %q", *resumes)
	}
	if len(*waits) != 2 {
		t.Errorf("waited %d times between connections, want 2", len(*waits))
	}
}

func TestStreamGivesUpWhenNothingArrives(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
	}))
	defer srv.Close()
	c, _ := testConfig(t, srv)
	var last error
	for _, err := range c.Stream(t.Context(), &Request{Method: http.MethodGet, Path: "/v1/stream"}, nil) {
		last = err
	}
	if last == nil || !strings.Contains(last.Error(), "dropped") {
		t.Errorf("an empty stream ended with %v", last)
	}
	if calls.Load() != 1+DefaultMaxRetries {
		t.Errorf("connected %d times, want %d", calls.Load(), 1+DefaultMaxRetries)
	}
}

// A server that closes a quiet stream when the token it was opened with
// expires, after only keepalives, is serving it: the stream connects again
// with a fresh token and the last frame's id as often as that happens,
// past the retry limit, until the end frame.
func TestStreamFollowsAQuietStreamPastItsTokens(t *testing.T) {
	const quiet = 2*DefaultMaxRetries + 2
	var (
		conns   atomic.Int32
		resumes []string
		bearers []string
		minted  atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := conns.Add(1)
		resumes = append(resumes, r.Header.Get("Last-Event-ID"))
		bearers = append(bearers, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "text/event-stream")
		switch {
		case n == 1:
			fmt.Fprint(w, "id: 1\nevent: tick\ndata: {}\n\n")
		case n <= 1+quiet:
			// Nothing happened while this token lived: a keepalive, then
			// the close at its expiry.
			fmt.Fprint(w, ": keepalive\n\n")
		default:
			fmt.Fprint(w, "id: 2\nevent: end\ndata: {}\n\n")
		}
	}))
	defer srv.Close()
	tokens := TokenSourceFunc(func(context.Context) (Token, error) {
		return Token{Value: "token-" + strconv.Itoa(int(minted.Add(1))), Expiry: time.Now().Add(5 * time.Minute)}, nil
	})
	c, waits := testConfig(t, srv, WithTokenSource(tokens))
	var ids []string
	for f, err := range c.Stream(t.Context(), &Request{Method: http.MethodGet, Path: "/v1/stream"}, func(f Frame) bool { return f.Event == "end" }) {
		if err != nil {
			t.Fatalf("the stream ended with %v after %d connections", err, conns.Load())
		}
		ids = append(ids, f.ID)
	}
	if strings.Join(ids, ",") != "1,2" {
		t.Errorf("frames %v, want 1 and 2", ids)
	}
	if got := int(conns.Load()); got != quiet+2 {
		t.Errorf("connected %d times, want %d", got, quiet+2)
	}
	for i, id := range resumes[1:] {
		if id != "1" {
			t.Errorf("connection %d resumed after %q, want 1", i+2, id)
		}
	}
	seen := map[string]bool{}
	for _, b := range bearers {
		if seen[b] {
			t.Errorf("bearer %q presented twice, want a fresh one per connection", b)
		}
		seen[b] = true
	}
	for i, d := range *waits {
		if d > DefaultMinBackoff {
			t.Errorf("wait %d = %v, want the first backoff after a served connection", i, d)
		}
	}
}

func TestStreamStopsWithTheLoop(t *testing.T) {
	srv, resumes := eventServer(t, 5)
	defer srv.Close()
	c, _ := testConfig(t, srv)
	for f := range c.Stream(t.Context(), &Request{Method: http.MethodGet, Path: "/v1/stream"}, nil) {
		if f.ID == "1" {
			break
		}
	}
	if len(*resumes) != 1 {
		t.Errorf("a loop that stopped connected %d times", len(*resumes))
	}
}

func TestStreamReturnsAConnectError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusForbidden, "forbidden", "No.")
	}))
	defer srv.Close()
	c, _ := testConfig(t, srv)
	for _, err := range c.Stream(t.Context(), &Request{Method: http.MethodGet, Path: "/v1/stream"}, nil) {
		if !errors.Is(err, ErrForbidden) {
			t.Errorf("a refused stream: %v", err)
		}
	}
}

func TestStreamEndsWithTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "id: 1\ndata: {}\n\n")
		cancel()
	}))
	defer srv.Close()
	c, _ := testConfig(t, srv)
	var last error
	for _, err := range c.Stream(ctx, &Request{Method: http.MethodGet, Path: "/v1/stream"}, nil) {
		if err != nil {
			last = err
		}
	}
	if !errors.Is(last, context.Canceled) {
		t.Errorf("a canceled stream ended with %v", last)
	}
}

func TestStreamStopsWhenTheWaitIsCanceled(t *testing.T) {
	srv, _ := eventServer(t, 5)
	defer srv.Close()
	c, _ := testConfig(t, srv)
	c.sleep = func(context.Context, time.Duration) error { return context.Canceled }
	var last error
	for _, err := range c.Stream(t.Context(), &Request{Method: http.MethodGet, Path: "/v1/stream"}, nil) {
		if err != nil {
			last = err
		}
	}
	if !errors.Is(last, context.Canceled) {
		t.Errorf("a canceled wait ended with %v", last)
	}
}

// liveServer serves three frames, then holds the connection open with a
// keepalive comment every 100ms, as the API does for a session that is
// still open.
func liveServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 1; i <= 3; i++ {
			fmt.Fprintf(w, "id: %d\ndata: {}\n\n", i)
		}
		w.(http.Flusher).Flush()
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-tick.C:
				fmt.Fprint(w, ": keepalive\n\n")
				w.(http.Flusher).Flush()
			}
		}
	}))
}

func TestStreamStopsAtOnceOnALiveConnection(t *testing.T) {
	srv := liveServer(t)
	defer srv.Close()
	c, _ := testConfig(t, srv)
	done := make(chan error, 1)
	go func() {
		// No deadline: stopping must not wait for the stream to end.
		for f, err := range c.Stream(context.Background(), &Request{Method: http.MethodGet, Path: "/s"}, nil) {
			if err != nil {
				done <- err
				return
			}
			if f.ID == "2" {
				break
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the loop stopped, but Stream did not return while the connection stayed open")
	}
}

func TestStreamTimeoutBoundsTheConnect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()
	c, _ := testConfig(t, srv, WithTimeout(50*time.Millisecond), WithMaxRetries(0))
	start := time.Now()
	for _, err := range c.Stream(t.Context(), &Request{Method: http.MethodGet, Path: "/s"}, nil) {
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("a stream that never answers: %v", err)
		}
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the stream waited %v past a 50ms timeout", took)
	}
}

func TestStreamTimeoutSparesTheStream(t *testing.T) {
	srv := liveServer(t)
	defer srv.Close()
	c, _ := testConfig(t, srv, WithTimeout(50*time.Millisecond))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	n := 0
	start := time.Now()
	for _, err := range c.Stream(ctx, &Request{Method: http.MethodGet, Path: "/s"}, nil) {
		if err != nil {
			t.Fatal(err)
		}
		if n++; n == 3 {
			break
		}
		// A reader slower than the timeout keeps its stream.
		time.Sleep(100 * time.Millisecond)
	}
	if time.Since(start) < 150*time.Millisecond {
		t.Error("the reader did not outlast the timeout")
	}
}

func TestStreamEndsOnAnOversizedEvent(t *testing.T) {
	var connects atomic.Int32
	big := strings.Repeat("x", sse.MaxLine+1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connects.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "id: 1\ndata: {}\n\nid: 2\ndata: %s\n\n", big)
	}))
	defer srv.Close()
	c, _ := testConfig(t, srv)
	var last error
	for _, err := range c.Stream(t.Context(), &Request{Method: http.MethodGet, Path: "/s"}, nil) {
		last = err
	}
	if !errors.Is(last, bufio.ErrTooLong) || connects.Load() != 1 {
		t.Errorf("an event past the bound: %v after %d connections, want ErrTooLong after 1", last, connects.Load())
	}
}

func TestStreamResumesFromTheIDOfAnEventWithNoData(t *testing.T) {
	var resumes []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		resumes = append(resumes, r.Header.Get("Last-Event-ID"))
		n := len(resumes)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			fmt.Fprint(w, "id: 1\ndata: {}\n\nid: 2\n\n")
			return
		}
		fmt.Fprint(w, "id: 3\nevent: end\ndata: {}\n\n")
	}))
	defer srv.Close()
	c, _ := testConfig(t, srv)
	var got []string
	for f, err := range c.Stream(t.Context(), &Request{Method: http.MethodGet, Path: "/v1/stream"}, func(f Frame) bool { return f.Event == "end" }) {
		if err != nil {
			t.Fatal(err)
		}
		if len(f.Data) == 0 {
			t.Errorf("an empty event was yielded: %+v", f)
		}
		got = append(got, f.ID)
	}
	if strings.Join(got, ",") != "1,3" {
		t.Errorf("frames %v, want 1,3", got)
	}
	if strings.Join(resumes, ",") != ",2" {
		t.Errorf("connections resumed after %q, want the empty event's id", resumes)
	}
}

// A 204 says that the stream is over, on the first connection and on one
// that resumes: the loop ends with no error, and nothing connects again.
func TestStreamEndsOnA204(t *testing.T) {
	for name, frames := range map[string][]string{"at once": nil, "after a drop": {"1", "2"}} {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if r.Header.Get("Last-Event-ID") == "2" || frames == nil {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			for _, id := range frames {
				fmt.Fprintf(w, "id: %s\ndata: {}\n\n", id)
			}
		}))
		c, _ := testConfig(t, srv)
		var got []string
		for f, err := range c.Stream(t.Context(), &Request{Method: http.MethodGet, Path: "/v1/stream"}, nil) {
			if err != nil {
				t.Errorf("%s: %v", name, err)
				break
			}
			got = append(got, f.ID)
		}
		srv.Close()
		if want := min(len(frames), 1) + 1; int(calls.Load()) != want || !slices.Equal(got, frames) {
			t.Errorf("%s: frames %v over %d connections, want %v over %d", name, got, calls.Load(), frames, want)
		}
	}
}

func TestStreamGivesUpOnAnAnswerThatIsNotAnEventStream(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<html>\nsign in\n</html>\n")
	}))
	defer srv.Close()
	c, _ := testConfig(t, srv)
	var err error
	for _, e := range c.Stream(t.Context(), &Request{Method: http.MethodGet, Path: "/v1/stream"}, nil) {
		err = e
	}
	if err == nil || !strings.Contains(err.Error(), "text/html") || calls.Load() != 1 {
		t.Fatalf("err = %v after %d connections; want one connection and an error naming the type", err, calls.Load())
	}
}

func TestStreamGivesUpOnLinesThatAreNoEventStream(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "<html>\nsign in\n\n</html>\n")
	}))
	defer srv.Close()
	c, _ := testConfig(t, srv)
	var err error
	for _, e := range c.Stream(t.Context(), &Request{Method: http.MethodGet, Path: "/v1/stream"}, nil) {
		err = e
	}
	if err == nil || calls.Load() != int32(c.maxRetries+1) {
		t.Fatalf("err = %v after %d connections; want a give-up after the retries", err, calls.Load())
	}
}
