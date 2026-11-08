// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package sse

import (
	"bufio"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestReaderReadsFrames(t *testing.T) {
	stream := ": keepalive\n\n" +
		"id: 1\nevent: user.message\ndata: {\"seq\":1}\n\n" +
		"retry: 1000\n\n" +
		"event: delta\ndata: one\ndata: two\n\n" +
		"id: 2\ndata:no-space\n\n"
	r := NewReader(strings.NewReader(stream))
	want := []Frame{
		{ID: "1", Event: "user.message", Data: []byte(`{"seq":1}`)},
		{Event: "delta", Data: []byte("one\ntwo")},
		{ID: "2", Data: []byte("no-space")},
	}
	for i, w := range want {
		got, err := r.Next()
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		if got.ID != w.ID || got.Event != w.Event || string(got.Data) != string(w.Data) {
			t.Errorf("frame %d = %+v, want %+v", i, got, w)
		}
	}
	if _, err := r.Next(); !errors.Is(err, io.EOF) {
		t.Errorf("after the last frame: %v, want io.EOF", err)
	}
}

func TestReaderReportsATruncatedFrame(t *testing.T) {
	r := NewReader(strings.NewReader("id: 3\nevent: agent.message\ndata: {\"se"))
	if _, err := r.Next(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("a frame cut off: %v, want io.ErrUnexpectedEOF", err)
	}
}

func TestReaderReportsALineTooLong(t *testing.T) {
	r := NewReader(strings.NewReader("data: " + strings.Repeat("x", MaxLine+1) + "\n\n"))
	if _, err := r.Next(); err == nil || errors.Is(err, io.EOF) {
		t.Errorf("a line past MaxLine: %v, want an error", err)
	}
}

func TestReaderEndsCleanlyAfterAComment(t *testing.T) {
	r := NewReader(strings.NewReader(": keepalive\n"))
	if _, err := r.Next(); !errors.Is(err, io.EOF) {
		t.Errorf("a stream of a comment: %v, want io.EOF", err)
	}
}

func TestReaderHearsAKeepalive(t *testing.T) {
	silent := NewReader(strings.NewReader(""))
	if _, err := silent.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("an empty stream: %v, want io.EOF", err)
	}
	if silent.Heard() {
		t.Error("an empty stream was heard")
	}
	quiet := NewReader(strings.NewReader(": keepalive\n\n"))
	if quiet.Heard() {
		t.Error("heard before reading")
	}
	if _, err := quiet.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("a stream of a keepalive: %v, want io.EOF", err)
	}
	if !quiet.Heard() {
		t.Error("a keepalive was not heard")
	}
}

// repeatReader yields line n times.
type repeatReader struct {
	line string
	n    int
	off  int
}

func (r *repeatReader) Read(p []byte) (int, error) {
	if r.n == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.line[r.off:])
	r.off += n
	if r.off == len(r.line) {
		r.off = 0
		r.n--
	}
	return n, nil
}

func TestAnEventOverTheLimitEndsTheStream(t *testing.T) {
	line := "data: " + strings.Repeat("x", 1000) + "\n"
	rd := NewReader(io.MultiReader(&repeatReader{line: line, n: 40000}, strings.NewReader("\n")))
	f, err := rd.Next()
	if !errors.Is(err, bufio.ErrTooLong) {
		t.Fatalf("a %d byte event was accepted (err=%v); want bufio.ErrTooLong past MaxLine=%d", len(f.Data), err, MaxLine)
	}
}

func TestAnEventUnderTheLimitIsRead(t *testing.T) {
	line := "data: " + strings.Repeat("x", 1000) + "\n"
	rd := NewReader(io.MultiReader(&repeatReader{line: line, n: 100}, strings.NewReader("\n")))
	f, err := rd.Next()
	if err != nil || len(f.Data) != 100*1000+99 {
		t.Fatalf("got %d bytes, err %v", len(f.Data), err)
	}
}

func TestReaderFollowsTheStandardsLineEndsAndBOM(t *testing.T) {
	in := "\xef\xbb\xbfid: 1\rdata: a\r\ndata: b\r\rdata: c\n\n"
	rd := NewReader(strings.NewReader(in))
	f, err := rd.Next()
	if err != nil || f.ID != "1" || string(f.Data) != "a\nb" {
		t.Fatalf("first frame = %+v, %v", f, err)
	}
	f, err = rd.Next()
	if err != nil || string(f.Data) != "c" {
		t.Fatalf("second frame = %+v, %v", f, err)
	}
	// A CR at the end of a read waits for an LF that may follow.
	rd = NewReader(iotest.OneByteReader(strings.NewReader("data: x\r\n\r\n")))
	if f, err = rd.Next(); err != nil || string(f.Data) != "x" {
		t.Fatalf("one-byte reads: %+v, %v", f, err)
	}
	if _, err = rd.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("after the frame: %v, want io.EOF", err)
	}
}

func TestAnEventWithAnIDAndNoDataIsNotReturnedButItsIDIsKept(t *testing.T) {
	rd := NewReader(strings.NewReader("id: 7\n\ndata: x\n\n"))
	f, err := rd.Next()
	if err != nil || string(f.Data) != "x" || f.ID != "" {
		t.Fatalf("frame = %+v, %v; want the data frame only", f, err)
	}
	if rd.LastID() != "7" {
		t.Fatalf("LastID = %q, want 7", rd.LastID())
	}
}

func TestOnlyFramesIDsAndCommentsAreHeard(t *testing.T) {
	for in, want := range map[string]bool{
		"<html>\n\nsign in\n\n": false,
		": ka\n\n":              true,
		"id: 1\n\n":             true,
		"data: x\n\n":           true,
	} {
		rd := NewReader(strings.NewReader(in))
		for {
			if _, err := rd.Next(); err != nil {
				break
			}
		}
		if rd.Heard() != want {
			t.Errorf("Heard after %q = %v, want %v", in, rd.Heard(), want)
		}
	}
}
