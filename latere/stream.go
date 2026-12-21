// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package latere

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"mime"
	"net/http"

	"latere.ai/x/sdk-go/internal/sse"
)

// A Frame is one event of a server-sent event stream.
type Frame struct {
	// ID is the frame's id; the stream resumes after the last one read.
	// Empty for a frame the server does not replay, such as a live delta.
	ID string
	// Event names the frame's kind.
	Event string
	// Data is the frame's payload, usually JSON.
	Data []byte
}

// Stream sends r, a request for a server-sent event stream, and returns an
// iterator over its frames. When the connection drops before done reports a
// frame as the stream's last, Stream connects again with the Last-Event-ID
// header naming the last frame read, so no frame is lost or repeated. It
// waits between attempts with the configured backoff, and gives up with an
// error after the configured number of retries in a row on which the
// server sent nothing of an event stream, and at once when an answer is not
// one (its Content-Type is not text/event-stream). A connection that
// delivered a frame, or only a comment such as a keepalive, was being
// served: a server that closes a quiet stream when the token it was opened
// with expires is followed for as long as it keeps answering.
//
// The iteration ends after the frame done reports, when the server answers
// 204, which says that the stream is over, when the loop stops, when ctx
// ends, or with an error. A frame longer than sse.MaxLine ends it
// with an error matching bufio.ErrTooLong, since reconnecting would read
// the same frame again. Each yielded frame's Data is the caller's to keep.
// done may be nil for a stream that ends only with ctx.
func (c *Config) Stream(ctx context.Context, r *Request, done func(Frame) bool) iter.Seq2[Frame, error] {
	return func(yield func(Frame, error) bool) {
		req := *r
		req.Header = r.Header.Clone()
		if req.Header == nil {
			req.Header = http.Header{}
		}
		req.Header.Set("Accept", "text/event-stream")
		failures := 0
		for {
			resp, err := c.Open(ctx, &req)
			if err != nil {
				yield(Frame{}, err)
				return
			}
			if resp.StatusCode == http.StatusNoContent {
				// The server has no more to send, and says so to stop a
				// client from connecting again.
				closeStream(resp)
				return
			}
			if mt, _, perr := mime.ParseMediaType(resp.Header.Get("Content-Type")); perr != nil || mt != "text/event-stream" {
				closeStream(resp)
				yield(Frame{}, fmt.Errorf("latere: the answer to the stream of %s is %q, not text/event-stream", c.where(r), resp.Header.Get("Content-Type")))
				return
			}
			lastID, heard, finished, stopped, readErr := c.readFrames(resp, done, yield)
			closeStream(resp)
			if finished || stopped {
				return
			}
			if errors.Is(readErr, bufio.ErrTooLong) {
				yield(Frame{}, fmt.Errorf("latere: the stream of %s holds an event larger than %d bytes, the most the SDK reads: %w", c.where(r), sse.MaxLine, readErr))
				return
			}
			if ctx.Err() != nil {
				yield(Frame{}, fmt.Errorf("latere: the stream of %s: %w", c.where(r), ctx.Err()))
				return
			}
			if lastID != "" {
				req.Header.Set("Last-Event-ID", lastID)
			}
			if heard {
				failures = 0
			}
			if failures >= c.maxRetries {
				yield(Frame{}, fmt.Errorf("latere: the stream of %s dropped: %w", c.where(r), readErr))
				return
			}
			if err := c.sleep(ctx, c.backoff(failures)); err != nil {
				yield(Frame{}, fmt.Errorf("latere: the stream of %s: %w", c.where(r), err))
				return
			}
			failures++
		}
	}
}

// readFrames yields the frames of one connection. It returns the id of the
// last frame with one, whether the server sent anything on the connection,
// whether done reported the last frame, whether the loop stopped, and the
// error that ended the connection otherwise.
func (c *Config) readFrames(resp *http.Response, done func(Frame) bool, yield func(Frame, error) bool) (lastID string, heard, finished, stopped bool, err error) {
	r := sse.NewReader(resp.Body)
	for {
		f, err := r.Next()
		// An event with an id and no data is not returned, but the stream
		// resumes after its id.
		if r.LastID() != "" {
			lastID = r.LastID()
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return lastID, r.Heard(), false, false, err
		}
		frame := Frame{ID: f.ID, Event: f.Event, Data: f.Data}
		if frame.ID != "" {
			lastID = frame.ID
		}
		if !yield(frame, nil) {
			return lastID, true, false, true, nil
		}
		if done != nil && done(frame) {
			return lastID, true, true, false, nil
		}
	}
}

// closeStream closes a stream's body without reading what is left of it: a
// live stream never ends on its own, so draining it would wait for the
// next keepalive or for ctx. The connection is not reused, and a failed
// close changes nothing for a stream that is done, so the error is dropped.
func closeStream(resp *http.Response) {
	_ = resp.Body.Close()
}
