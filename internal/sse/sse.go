// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

// Package sse reads a server-sent event stream, the text/event-stream
// format of the HTML standard: frames of "field: value" lines ended by a
// blank line, with comment lines that start with a colon.
package sse

import (
	"bufio"
	"bytes"
	"io"
	"strings"
)

// A Frame is one event of the stream.
type Frame struct {
	// ID is the frame's id field; empty when the frame had none.
	ID string
	// Event is the frame's event field; empty when the frame had none,
	// which the standard reads as "message".
	Event string
	// Data is the frame's data lines joined by newlines.
	Data []byte
}

// MaxLine bounds one line of the stream and the data of one event (all its
// data lines together); past either, the read ends with bufio.ErrTooLong.
// An event's JSON is one line, and the API takes request bodies of at most
// 8 MiB, so twice that leaves room for what the server adds to an event.
// The line buffer grows to it only for a line that needs it.
const MaxLine = 16 << 20

// A Reader reads frames from a stream.
type Reader struct {
	s *bufio.Scanner
	// heard reports that the stream sent a frame, an id or a comment.
	heard bool
	// lastID is the last id field the stream sent, kept across frames.
	lastID string
	// first is true until the first line is read; a byte order mark at the
	// start of the stream is dropped.
	first bool
}

// scanLines is bufio.ScanLines with the line ends of the HTML standard:
// LF, CRLF or a lone CR.
func scanLines(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	i := bytes.IndexAny(data, "\r\n")
	if i < 0 {
		if atEOF {
			return len(data), data, nil
		}
		return 0, nil, nil
	}
	if data[i] == '\n' {
		return i + 1, data[:i], nil
	}
	// A CR: an LF right after it belongs to the same line end, so with
	// the CR last in the buffer the reader waits for one more byte.
	if i+1 == len(data) && !atEOF {
		return 0, nil, nil
	}
	if i+1 < len(data) && data[i+1] == '\n' {
		return i + 2, data[:i], nil
	}
	return i + 1, data[:i], nil
}

// NewReader returns a Reader over r.
func NewReader(r io.Reader) *Reader {
	s := bufio.NewScanner(r)
	s.Split(scanLines)
	s.Buffer(make([]byte, 0, 64<<10), MaxLine)
	return &Reader{s: s, first: true}
}

// Heard reports whether the stream has sent anything of an event stream
// yet: a frame, an id, or a comment such as a keepalive. A server that
// sends a keepalive is serving the stream even when it has no event to
// send; lines that are none of these, such as an HTML page's, do not count.
func (r *Reader) Heard() bool { return r.heard }

// LastID returns the last id the stream sent, including one on an event
// that carried no data and so was not returned by Next. A stream that drops
// resumes after it.
func (r *Reader) LastID() string { return r.lastID }

// Next returns the next frame that carries data; an event with an id and
// no data is not returned, as the standard says, but its id is kept for
// LastID. It returns
// io.EOF when the stream ends cleanly between frames, io.ErrUnexpectedEOF
// when it ends inside one, and the read's error otherwise. Comments and
// fields other than id, event and data are skipped.
func (r *Reader) Next() (Frame, error) {
	var (
		f       Frame
		data    bytes.Buffer
		started bool
		hasData bool
	)
	for r.s.Scan() {
		line := r.s.Text()
		if r.first {
			line = strings.TrimPrefix(line, "\ufeff")
			r.first = false
		}
		if line == "" {
			if hasData {
				f.Data = data.Bytes()
				r.heard = true
				return f, nil
			}
			// A blank line after only comments or unknown fields ends
			// nothing a reader wants.
			f, started = Frame{}, false
			continue
		}
		started = true
		if strings.HasPrefix(line, ":") {
			r.heard = true
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "id":
			f.ID = value
			r.lastID = value
			r.heard = true
		case "event":
			f.Event = value
		case "data":
			if data.Len()+len(value)+1 > MaxLine {
				return Frame{}, bufio.ErrTooLong
			}
			if hasData {
				data.WriteByte('\n')
			}
			data.WriteString(value)
			hasData = true
		}
	}
	if err := r.s.Err(); err != nil {
		return Frame{}, err
	}
	if started && hasData {
		return Frame{}, io.ErrUnexpectedEOF
	}
	return Frame{}, io.EOF
}
