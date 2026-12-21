// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package agents

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"latere.ai/x/sdk-go/latere"
)

// BasePath is the path the API serves the agents capability under, below
// the base URL a Config names: every request the package sends is under
// it. A program that takes the address of the agents API as one URL with
// this path, as a command's flag may, cuts it off to name the base URL
// WithBaseURL takes.
const BasePath = "/v1/agents"

// Client reaches the agents capability of the Latere API: sessions and
// their events. It is safe for concurrent use.
type Client struct {
	cfg *latere.Config
}

// New returns a Client that sends its requests as cfg says. A cfg not
// built with latere.NewConfig makes every call fail with an error saying
// so.
func New(cfg *latere.Config) *Client {
	return &Client{cfg: cfg}
}

// errNoID is returned before any request when a session id is empty.
var errNoID = errors.New("agents: the session id is empty")

// sessionPath is the path of a session, or of one of its sub-resources.
func sessionPath(id string, rest string) string {
	return BasePath + "/sessions/" + url.PathEscape(id) + rest
}

// ArchiveFilter says whether a list includes archived sessions.
type ArchiveFilter string

// The archive filters of ListSessionsParams.
const (
	// ArchivedExcluded leaves archived sessions out; the default.
	ArchivedExcluded ArchiveFilter = "false"
	// ArchivedOnly lists archived sessions alone.
	ArchivedOnly ArchiveFilter = "true"
	// ArchivedIncluded lists archived sessions with the others.
	ArchivedIncluded ArchiveFilter = "any"
)

// ListSessionsParams narrows a list of sessions. The zero value lists the
// caller's sessions that are not archived, newest first.
type ListSessionsParams struct {
	// Agent keeps the sessions of one agent, by its id or its name.
	Agent string
	// Status keeps the sessions in one state.
	Status Status
	// Runner keeps the sessions that run where it says.
	Runner Runner
	// Archived says whether archived sessions are listed.
	Archived ArchiveFilter
	// Root keeps the sessions of the fork tree whose top is this session.
	Root string
	// Parent keeps the sessions forked from this session.
	Parent string
	// Trigger keeps the sessions this trigger started.
	Trigger string
	// MetadataKey and MetadataValue keep the sessions whose metadata holds
	// the key with exactly the value. The API takes one such entry.
	MetadataKey, MetadataValue string
	// GroupByTree lists one session per fork tree, the tree's newest.
	GroupByTree bool
	// Limit is how many sessions a page holds at most, up to 500; the API
	// chooses when it is zero.
	Limit int
	// Cursor asks ListSessionsPage for the page after the one that
	// returned it. ListSessions ignores it.
	Cursor string
}

// query encodes the parameters for a list request.
func (p *ListSessionsParams) query(cursor string) url.Values {
	q := url.Values{}
	if p == nil {
		p = &ListSessionsParams{}
	}
	set := func(k, v string) {
		if v != "" {
			q.Set(k, v)
		}
	}
	set("agent", p.Agent)
	set("status", string(p.Status))
	set("runner", string(p.Runner))
	set("archived", string(p.Archived))
	set("root", p.Root)
	set("parent", p.Parent)
	set("trigger", p.Trigger)
	if p.MetadataKey != "" {
		q.Set("metadata."+p.MetadataKey, p.MetadataValue)
	}
	if p.GroupByTree {
		q.Set("group", "tree")
	}
	if p.Limit > 0 {
		q.Set("limit", strconv.Itoa(p.Limit))
	}
	set("cursor", cursor)
	return q
}

// ListSessions returns an iterator over the sessions params keeps, newest
// first, fetching pages as the loop needs them. An error ends the iteration
// after it is yielded.
func (c *Client) ListSessions(ctx context.Context, params *ListSessionsParams) iter.Seq2[*Session, error] {
	return latere.Items(ctx, func(ctx context.Context, cursor string) (*latere.Page[*Session], error) {
		return c.listPage(ctx, params, cursor)
	})
}

// ListSessionsPage returns one page of the sessions params keeps, starting
// at params.Cursor, and the cursor of the next page in NextCursor.
func (c *Client) ListSessionsPage(ctx context.Context, params *ListSessionsParams) (*latere.Page[*Session], error) {
	cursor := ""
	if params != nil {
		cursor = params.Cursor
	}
	return c.listPage(ctx, params, cursor)
}

func (c *Client) listPage(ctx context.Context, params *ListSessionsParams, cursor string) (*latere.Page[*Session], error) {
	var page latere.Page[*Session]
	err := c.cfg.Do(ctx, &latere.Request{Method: http.MethodGet, Path: BasePath + "/sessions", Query: params.query(cursor)}, &page)
	if err != nil {
		return nil, err
	}
	return &page, nil
}

// GetSession returns the session id names. It returns an error matching
// latere.ErrNotFound when there is no such session the caller may read.
func (c *Client) GetSession(ctx context.Context, id string) (*Session, error) {
	if id == "" {
		return nil, errNoID
	}
	var out Session
	if err := c.cfg.Do(ctx, &latere.Request{Method: http.MethodGet, Path: sessionPath(id, "")}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CreateSessionParams describes a new session.
type CreateSessionParams struct {
	// Agent is the agent to talk to, by its id or its name. Required.
	Agent string
	// Message is the first message, sent with the creation; empty to send
	// one later with Client.SendMessage.
	Message string
	// Title names the session for a person.
	Title string
	// Attended says a person follows the session, so it may stop to ask
	// them things.
	Attended bool
	// Metadata holds labels of the caller's own, which every read returns
	// and ListSessionsParams can filter on.
	Metadata map[string]string
	// Machine names where the session's commands run, such as one of the
	// person's computers: Kind MachineDevice, Environment the computer's id
	// and Workdir a folder it shares. Nil leaves it to the agent.
	Machine *Machine
	// IdempotencyKey makes a repeated creation return the first session
	// instead of a second; one is generated when it is empty.
	IdempotencyKey string
}

// CreateSession creates a session and returns it. A creation that fails on
// the network is retried with the same idempotency key, so it creates at
// most one session.
func (c *Client) CreateSession(ctx context.Context, params *CreateSessionParams) (*Session, error) {
	if params == nil || params.Agent == "" {
		return nil, errors.New("agents: CreateSessionParams.Agent is required")
	}
	body := map[string]any{"agent": params.Agent}
	if params.Message != "" {
		body["message"] = params.Message
	}
	if params.Title != "" {
		body["title"] = params.Title
	}
	if params.Attended {
		body["attended"] = true
	}
	if len(params.Metadata) > 0 {
		body["metadata"] = params.Metadata
	}
	if params.Machine != nil {
		body["machine"] = params.Machine
	}
	var out Session
	req := &latere.Request{Method: http.MethodPost, Path: BasePath + "/sessions", Body: body, IdempotencyKey: keyOr(params.IdempotencyKey)}
	if err := c.cfg.Do(ctx, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ArchiveSession archives a session, which leaves it out of lists by
// default, and returns it. Archiving an archived session changes nothing.
func (c *Client) ArchiveSession(ctx context.Context, id string) (*Session, error) {
	return c.action(ctx, id, "/archive", nil)
}

// UnarchiveSession brings an archived session back into lists, and returns
// it. Unarchiving a session that is not archived changes nothing.
func (c *Client) UnarchiveSession(ctx context.Context, id string) (*Session, error) {
	return c.action(ctx, id, "/unarchive", nil)
}

// EndSession ends an idle session, so it takes no more messages, and
// returns it. reason is StopCompleted for work that is done or StopCanceled
// for work given up. It returns an error matching latere.ErrConflict for a
// session that is running or already ended: interrupt a running session
// first.
func (c *Client) EndSession(ctx context.Context, id string, reason StopReason) (*Session, error) {
	if reason != StopCompleted && reason != StopCanceled {
		return nil, fmt.Errorf("agents: EndSession: the reason is %q, not StopCompleted or StopCanceled", reason)
	}
	return c.action(ctx, id, "/end", map[string]any{"reason": reason})
}

// DeleteSession deletes a session, its log and its files for good. Forks
// of the session keep their own copy of the log. It returns an error
// matching latere.ErrConflict for a running session: interrupt it first.
func (c *Client) DeleteSession(ctx context.Context, id string) error {
	if id == "" {
		return errNoID
	}
	return c.cfg.Do(ctx, &latere.Request{Method: http.MethodDelete, Path: sessionPath(id, "")}, nil)
}

// PolicyMode is how a session's next steps decide whether a tool call needs
// a person's approval.
type PolicyMode string

// The approval modes of UpdateSessionParams.
const (
	// PolicyPlan plans without running anything that changes state.
	PolicyPlan PolicyMode = "plan"
	// PolicyConfirm asks before every call that changes something.
	PolicyConfirm PolicyMode = "confirm"
	// PolicyProgressive asks only for calls its policy marks as needing
	// a person.
	PolicyProgressive PolicyMode = "progressive"
)

// UpdateSessionParams changes a session. A field left at its zero value
// keeps what the session has; set at least one.
type UpdateSessionParams struct {
	// Model changes the model the session's next turn runs on, its
	// reasoning level, or both; nil keeps both.
	Model *ModelChange
	// Policy is the approval mode of the session's next steps.
	Policy PolicyMode
	// Title renames the session.
	Title string
	// Metadata sets labels on the session: each key is set to its value,
	// and the session's other labels are kept.
	Metadata map[string]string
	// DeleteMetadata removes the labels it names.
	DeleteMetadata []string
}

// A ModelChange is a change to the model a session runs on. Set Name,
// Reasoning or both; a field left at its zero value keeps what the session
// runs. To return the reasoning to the level the agent names, set
// AgentReasoning instead of Reasoning.
type ModelChange struct {
	// Name is the model to switch to, such as "tier/thorough" for the
	// Thorough Effort level; empty keeps the session's model.
	Name string
	// Reasoning is the reasoning level to run at; empty keeps the session's.
	Reasoning ReasoningLevel
	// AgentReasoning returns the reasoning level to the agent's own. It
	// cannot be combined with Reasoning.
	AgentReasoning bool
}

// body returns the change as the API takes it, or an error naming what is
// wrong with it.
func (m *ModelChange) body() (map[string]string, error) {
	if m.Reasoning != "" && m.AgentReasoning {
		return nil, errors.New("agents: ModelChange sets both Reasoning and AgentReasoning")
	}
	out := map[string]string{}
	if m.Name != "" {
		out["name"] = m.Name
	}
	switch {
	case m.Reasoning != "":
		out["reasoning"] = string(m.Reasoning)
	case m.AgentReasoning:
		// An empty level is how the API returns to the agent's own.
		out["reasoning"] = ""
	}
	if len(out) == 0 {
		return nil, errors.New("agents: ModelChange changes nothing; set Name, Reasoning or AgentReasoning")
	}
	return out, nil
}

// UpdateSession changes a session's model, approval mode, title or labels
// and returns the session. A change applies from the session's next turn.
func (c *Client) UpdateSession(ctx context.Context, id string, params *UpdateSessionParams) (*Session, error) {
	if id == "" {
		return nil, errNoID
	}
	if params == nil {
		return nil, errors.New("agents: UpdateSession needs UpdateSessionParams")
	}
	body := map[string]any{}
	if params.Model != nil {
		m, err := params.Model.body()
		if err != nil {
			return nil, err
		}
		body["model"] = m
	}
	if params.Policy != "" {
		body["policy"] = map[string]any{"mode": params.Policy}
	}
	if params.Title != "" {
		body["title"] = params.Title
	}
	if len(params.Metadata) > 0 || len(params.DeleteMetadata) > 0 {
		// The API merges labels: a string sets its key, and null removes it.
		labels := make(map[string]*string, len(params.Metadata)+len(params.DeleteMetadata))
		for k, v := range params.Metadata {
			labels[k] = &v
		}
		for _, k := range params.DeleteMetadata {
			if _, set := params.Metadata[k]; set {
				return nil, fmt.Errorf("agents: UpdateSessionParams both sets and deletes the label %q", k)
			}
			labels[k] = nil
		}
		body["metadata"] = labels
	}
	if len(body) == 0 {
		return nil, errors.New("agents: UpdateSessionParams changes nothing")
	}
	var out Session
	// A change sets values rather than adding to them, so sending it again
	// has the effect of sending it once, and it is retried.
	req := &latere.Request{Method: http.MethodPatch, Path: sessionPath(id, ""), Body: body, Retry: latere.RetryAlways}
	if err := c.cfg.Do(ctx, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ResumeSessionParams resumes a session that stopped on its budget.
type ResumeSessionParams struct {
	// MaxCostMicroUSD raises the session's cost cap, in millionths of a US
	// dollar; zero keeps the cap and resumes once credit is available.
	MaxCostMicroUSD int64
	// Reason says why the session resumes, such as "budget_raised".
	Reason string
}

// ResumeSession resumes a session idle with StopBudget, once its cap is
// raised or credit is added, and returns it. It returns an error matching
// latere.ErrConflict for a session that is not stopped on its budget.
func (c *Client) ResumeSession(ctx context.Context, id string, params *ResumeSessionParams) (*Session, error) {
	body := map[string]any{}
	if params != nil {
		if params.MaxCostMicroUSD > 0 {
			body["max_cost_usd_micro"] = params.MaxCostMicroUSD
		}
		if params.Reason != "" {
			body["reason"] = params.Reason
		}
	}
	return c.action(ctx, id, "/resume", body)
}

// action posts to one of a session's action routes and returns the
// session.
func (c *Client) action(ctx context.Context, id, route string, body any) (*Session, error) {
	if id == "" {
		return nil, errNoID
	}
	var out Session
	req := &latere.Request{Method: http.MethodPost, Path: sessionPath(id, route), Body: body, IdempotencyKey: latere.NewIdempotencyKey()}
	if err := c.cfg.Do(ctx, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ForkSessionParams describes a fork of a session. A nil
// *ForkSessionParams forks at the last turn boundary.
type ForkSessionParams struct {
	// BeforeSeq forks just before the person's message at this sequence,
	// to send an edited message in its place as Message; zero forks at a
	// turn boundary.
	BeforeSeq int64
	// AtSeq forks at the turn boundary at this sequence, the session.status
	// that ended a turn, so the new session holds the log to the end of
	// that turn; zero forks at the last boundary. Set it or BeforeSeq, not
	// both.
	AtSeq int64
	// Title names the new session. Empty gives it the forked session's
	// title marked as its continuation, as "Notes (continued)".
	Title string
	// Untitled gives the new session no title at all, where an empty Title
	// gives it the forked session's. Set it or Title, not both.
	Untitled bool
	// Message is the new session's first message, sent in the same call.
	Message []ContentBlock
	// Attachments are the files that message carries. A file a message of
	// the forked session attached is kept by its Blob, without its bytes
	// being sent again.
	Attachments []NewAttachment
	// NewTree starts a fork tree of the new session's own, a new
	// conversation from the fork point: its root is its own id, and a list
	// by the forked session's root leaves it out. Its parent still names
	// the session it was forked from. False joins the forked session's
	// tree.
	NewTree bool
	// Attended says a person follows the new session.
	Attended bool
	// IdempotencyKey makes a repeated fork return the first fork; one is
	// generated when it is empty.
	IdempotencyKey string
}

// ForkSession creates a session that holds the log of session id up to a
// turn boundary, and returns the new session.
func (c *Client) ForkSession(ctx context.Context, id string, params *ForkSessionParams) (*Session, error) {
	if id == "" {
		return nil, errNoID
	}
	if params == nil {
		params = &ForkSessionParams{}
	}
	switch {
	case params.BeforeSeq > 0 && params.AtSeq > 0:
		return nil, errors.New("agents: ForkSessionParams sets both BeforeSeq and AtSeq")
	case params.Untitled && params.Title != "":
		return nil, errors.New("agents: ForkSessionParams sets both Title and Untitled")
	}
	if err := checkAttachments("ForkSessionParams", params.Attachments); err != nil {
		return nil, err
	}
	body := map[string]any{}
	if params.BeforeSeq > 0 {
		body["before_seq"] = params.BeforeSeq
	}
	if params.AtSeq > 0 {
		body["at_seq"] = params.AtSeq
	}
	switch {
	case params.Title != "":
		body["title"] = params.Title
	case params.Untitled:
		// The API reads an empty title as none, and an absent one as the
		// forked session's.
		body["title"] = ""
	}
	if len(params.Message) > 0 || len(params.Attachments) > 0 {
		body["message"] = messageBody(params.Message, params.Attachments)
	}
	if params.NewTree {
		body["tree"] = "new"
	}
	if params.Attended {
		body["attended"] = true
	}
	var out Session
	req := &latere.Request{Method: http.MethodPost, Path: sessionPath(id, "/fork"), Body: body, IdempotencyKey: keyOr(params.IdempotencyKey)}
	if err := c.cfg.Do(ctx, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListEventsParams says where a read of a session's log starts.
type ListEventsParams struct {
	// FromSeq is the sequence to start at; zero starts at the first event.
	FromSeq int64
	// Limit is how many events a page holds at most; the API chooses when
	// it is zero.
	Limit int
	// Cursor asks ListEventsPage for the page after the one that returned
	// it. ListEvents ignores it.
	Cursor string
}

// ListEvents returns an iterator over a session's log from params.FromSeq,
// fetching pages as the loop needs them. It ends at the newest event; use
// StreamEvents to wait for more.
func (c *Client) ListEvents(ctx context.Context, id string, params *ListEventsParams) iter.Seq2[*Event, error] {
	return latere.Items(ctx, func(ctx context.Context, cursor string) (*latere.Page[*Event], error) {
		return c.eventsPage(ctx, id, params, cursor)
	})
}

// ListEventsPage returns one page of a session's log and the cursor of the
// next page in NextCursor.
func (c *Client) ListEventsPage(ctx context.Context, id string, params *ListEventsParams) (*latere.Page[*Event], error) {
	cursor := ""
	if params != nil {
		cursor = params.Cursor
	}
	return c.eventsPage(ctx, id, params, cursor)
}

func (c *Client) eventsPage(ctx context.Context, id string, params *ListEventsParams, cursor string) (*latere.Page[*Event], error) {
	if id == "" {
		return nil, errNoID
	}
	q := url.Values{}
	if params != nil {
		if params.FromSeq > 0 {
			q.Set("from_seq", strconv.FormatInt(params.FromSeq, 10))
		}
		if params.Limit > 0 {
			q.Set("limit", strconv.Itoa(params.Limit))
		}
	}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	var page latere.Page[*Event]
	if err := c.cfg.Do(ctx, &latere.Request{Method: http.MethodGet, Path: sessionPath(id, "/events"), Query: q}, &page); err != nil {
		return nil, err
	}
	return &page, nil
}

// SendMessageParams is a message to a session.
type SendMessageParams struct {
	// Content is the message: text, and pictures for the model to see.
	// A message holds content, attachments or both.
	Content []ContentBlock
	// Attachments are the files the message carries, which the agent
	// finds in its working directory.
	Attachments []NewAttachment
	// Askable says your program shows the person an ask the platform may
	// put on the message, such as whether a long task should run at a
	// level that takes longer: the platform may then hold the message and
	// answer it with the ask as a refusal, rather than run it. A message
	// without it is never held to ask.
	Askable bool
	// Answers names the ask a refusal of an earlier copy of the message
	// carried, which this copy is sent in answer to, so it is not asked
	// again: at most MaxAnswersBytes, with no space around it.
	Answers string
	// SendNow asks a running turn to read the message before it does
	// anything else: a request to the model in flight is canceled, a
	// running command moves to the background and keeps running, and the
	// other calls have a second to return. When they return the turn goes
	// on and reads the message; otherwise it stops with StopInterrupted and
	// DetailSendNow, and the next turn starts at once with the message. On
	// an idle session it changes nothing.
	SendNow bool
	// IdempotencyKey makes a repeated send deliver the message once; one is
	// generated when it is empty.
	IdempotencyKey string
}

// MaxAnswersBytes is the longest SendMessageParams.Answers, in bytes.
const MaxAnswersBytes = 512

// A NewAttachment is a file a message carries: its bytes in Data, a file
// of the sender's Storage by its Source, which the platform reads when the
// message is sent, or a file a message of the session already carried by
// its Blob. Set one of the three.
type NewAttachment struct {
	// Name is the file's name: one path segment, at most
	// MaxAttachmentName bytes, and no other file of the message's.
	// Required.
	Name string `json:"name"`
	// MediaType is the type of Data; the platform reads it from the bytes
	// when it is empty. A Source's type is the one Storage keeps, so a
	// file with a Source names none.
	MediaType string `json:"media_type,omitempty"`
	// Data is the file's bytes, at most MaxAttachmentBytes. An empty,
	// non-nil slice is a file of no bytes and is sent as one.
	Data []byte `json:"data,omitzero"`
	// Source names a file of the sender's Storage, at most MaxSourceBytes:
	// how a file too large for Data goes, once it is uploaded.
	Source *AttachmentSource `json:"source,omitzero"`
	// Blob names a file a message of the session already carried, by the
	// Blob of its Attachment, which the platform keeps with that file's
	// media type and size without its bytes being sent again: how an
	// edited message, sent with ForkSession, keeps the files of the message
	// it replaces. A Blob names no MediaType.
	Blob string `json:"blob,omitempty"`
}

// The limits the hosted platform holds a message to. The images and the
// data of the files count in their base64 form toward MaxMessageBytes,
// beside the text; a file sent by its Source counts toward
// MaxMessageSourceBytes instead.
const (
	// MaxImages is how many image blocks a message holds.
	MaxImages = 8
	// MaxImageBytes is the largest picture, decoded.
	MaxImageBytes = 5 << 20
	// MaxAttachments is how many files a message carries, by data and by
	// source together.
	MaxAttachments = 8
	// MaxAttachmentBytes is the largest file a message carries as Data.
	MaxAttachmentBytes = 5 << 20
	// MaxSourceBytes is the largest file a message carries by its Source.
	MaxSourceBytes = 256 << 20
	// MaxMessageSourceBytes is the most the files a message carries by
	// their Source come to together.
	MaxMessageSourceBytes = 512 << 20
	// MaxMessageBytes is the largest message as the API reads it, as JSON.
	MaxMessageBytes = 8 << 20
	// MaxAttachmentName is the longest name of a file, in bytes; a
	// Source's Owner is held to it too.
	MaxAttachmentName = 255
	// MaxSourcePath is the longest Path of a Source, in bytes.
	MaxSourcePath = 1024
)

// SendMessage sends a message to a session and returns the event the
// message became. An idle session starts its next turn with it. While a
// turn runs, the message waits: the agent reads a person's at its next
// step, after the calls running when it arrived, or at once with SendNow,
// and WaitingMessages says whether it was read yet.
func (c *Client) SendMessage(ctx context.Context, id string, params *SendMessageParams) (*Event, error) {
	if params == nil || len(params.Content) == 0 && len(params.Attachments) == 0 {
		return nil, errors.New("agents: SendMessageParams holds no Content and no Attachments")
	}
	if err := checkAttachments("SendMessageParams", params.Attachments); err != nil {
		return nil, err
	}
	switch {
	case len(params.Answers) > MaxAnswersBytes:
		return nil, fmt.Errorf("agents: SendMessageParams.Answers is %d bytes, at most %d", len(params.Answers), MaxAnswersBytes)
	case params.Answers != strings.TrimSpace(params.Answers):
		return nil, errors.New("agents: SendMessageParams.Answers has space around it")
	}
	payload := messageBody(params.Content, params.Attachments)
	if params.Askable {
		payload["askable"] = true
	}
	if params.Answers != "" {
		payload["answers"] = params.Answers
	}
	if params.SendNow {
		payload["send_now"] = true
	}
	return c.send(ctx, id, EventUserMessage, payload, params.IdempotencyKey)
}

// messageBody is a message as the API takes it: its content, an empty
// list when it holds none, and its attachments when it carries any.
func messageBody(content []ContentBlock, attachments []NewAttachment) map[string]any {
	if content == nil {
		content = []ContentBlock{}
	}
	body := map[string]any{"content": content}
	if len(attachments) > 0 {
		body["attachments"] = attachments
	}
	return body
}

// checkAttachments returns an error naming the first file of a message,
// in the params of name, that the API would refuse for its shape.
func checkAttachments(name string, attachments []NewAttachment) error {
	for i, a := range attachments {
		set := 0
		for _, given := range []bool{a.Data != nil, a.Source != nil, a.Blob != ""} {
			if given {
				set++
			}
		}
		switch {
		case a.Name == "":
			return fmt.Errorf("agents: %s.Attachments[%d] has no Name", name, i)
		case set != 1:
			return fmt.Errorf("agents: %s.Attachments[%d] (%s) sets one of Data, Source and Blob", name, i, a.Name)
		case len(a.Name) > MaxAttachmentName:
			return fmt.Errorf("agents: %s.Attachments[%d]'s Name is %d bytes, at most %d", name, i, len(a.Name), MaxAttachmentName)
		case a.Source != nil && a.MediaType != "":
			return fmt.Errorf("agents: %s.Attachments[%d] (%s) names a MediaType beside its Source, whose type is the one Storage keeps", name, i, a.Name)
		case a.Blob != "" && a.MediaType != "":
			return fmt.Errorf("agents: %s.Attachments[%d] (%s) names a MediaType beside its Blob, whose type is the one its first message kept", name, i, a.Name)
		case a.Source != nil && len(a.Source.Path) > MaxSourcePath:
			return fmt.Errorf("agents: %s.Attachments[%d]'s Source.Path is %d bytes, at most %d", name, i, len(a.Source.Path), MaxSourcePath)
		}
	}
	return nil
}

// Interrupt stops a session's running turn and returns the event the
// interruption became. The session becomes idle with StopInterrupted. It
// also dismisses a question the session waits on.
func (c *Client) Interrupt(ctx context.Context, id string) (*Event, error) {
	return c.send(ctx, id, EventUserInterrupt, map[string]any{}, "")
}

// Withdraw takes back a waiting message the caller sent, the event
// eventID, before the agent reads it, and returns the event the
// withdrawal became. The agent never reads a withdrawn message, and it
// starts no turn. The API refuses it with latere.ErrConflict once the
// agent read the message, for a message sent while the session was idle,
// and for one already withdrawn, and with latere.ErrForbidden for a
// message someone else sent. To edit a waiting message, withdraw it and
// send the new text.
func (c *Client) Withdraw(ctx context.Context, id, eventID string) (*Event, error) {
	if eventID == "" {
		return nil, errors.New("agents: Withdraw names no event")
	}
	return c.send(ctx, id, EventUserWithdraw, map[string]any{"event_id": eventID}, "")
}

// AnswerQuestionParams answers the questions of one question call.
type AnswerQuestionParams struct {
	// ToolUseID is the question call's id, from its ToolUse. Required.
	ToolUseID string
	// Answers holds one entry per question, in the questions' order.
	Answers []Answer
	// IdempotencyKey makes a repeated answer count once; one is generated
	// when it is empty.
	IdempotencyKey string
}

// An Answer answers one question. Selected alone is a choice, Text alone an
// answer in the person's own words, both a choice with a note, and neither
// leaves the question to the agent.
type Answer struct {
	// Selected holds the labels of the chosen options.
	Selected []string `json:"selected,omitempty"`
	// Text is the person's own words.
	Text string `json:"text,omitempty"`
}

// AnswerQuestion answers a question the session asked, which resumes it,
// and returns the event the answer became.
func (c *Client) AnswerQuestion(ctx context.Context, id string, params *AnswerQuestionParams) (*Event, error) {
	if params == nil || params.ToolUseID == "" {
		return nil, errors.New("agents: AnswerQuestionParams.ToolUseID is required")
	}
	answers := params.Answers
	if answers == nil {
		answers = []Answer{}
	}
	return c.send(ctx, id, EventUserAnswer, map[string]any{"tool_use_id": params.ToolUseID, "answers": answers}, params.IdempotencyKey)
}

// Decision is the answer to a tool call or an approval.
type Decision string

// The decisions of ConfirmToolParams.
const (
	// DecisionAllow lets the call run.
	DecisionAllow Decision = "allow"
	// DecisionDeny refuses it; the agent is told and goes on without it.
	DecisionDeny Decision = "deny"
)

// ConfirmToolParams approves or denies a tool call or an approval.
type ConfirmToolParams struct {
	// ToolUseID names the tool call waiting for approval. Set it or
	// ApprovalID, not both.
	ToolUseID string
	// ApprovalID names an EventApprovalRequested that asks for approval.
	ApprovalID string
	// Decision is DecisionAllow or DecisionDeny. Required.
	Decision Decision
	// Note tells the agent why, in the person's words.
	Note string
	// Remember asks the session to apply the decision to calls like this
	// one, in the pattern the approval offered.
	Remember string
	// AnswerMS, DetailsOpened, SuggestionShown and Surface say how the
	// person answered, as ToolConfirmation names them, so the decision
	// service can tell a considered answer from a quick one. Set each one
	// the client measured and leave out each one it did not; never guess.
	// AnswerMS is from 0 to MaxAnswerMS: the milliseconds the question was
	// visible to the person, in a window that had focus, summed over the
	// times the person left and came back.
	AnswerMS        *int64
	DetailsOpened   *bool
	SuggestionShown *bool
	Surface         Surface
	// IdempotencyKey makes a repeated confirmation count once; one is
	// generated when it is empty.
	IdempotencyKey string
}

// howAnswered reports whether params say how the person answered.
func (p *ConfirmToolParams) howAnswered() bool {
	return p.AnswerMS != nil || p.DetailsOpened != nil || p.SuggestionShown != nil || p.Surface != ""
}

// ConfirmTool approves or denies a tool call or an approval the session is
// waiting on, which resumes it, and returns the event the decision became.
//
// A server from before the fields that say how the person answered refuses
// a confirmation that carries them as invalid_request. ConfirmTool then
// sends the confirmation once more without them, under a key of its own,
// so the person's decision is still recorded.
func (c *Client) ConfirmTool(ctx context.Context, id string, params *ConfirmToolParams) (*Event, error) {
	if params == nil || (params.ToolUseID == "") == (params.ApprovalID == "") {
		return nil, errors.New("agents: ConfirmToolParams needs exactly one of ToolUseID and ApprovalID")
	}
	if params.Decision != DecisionAllow && params.Decision != DecisionDeny {
		return nil, fmt.Errorf("agents: ConfirmToolParams.Decision is %q, not DecisionAllow or DecisionDeny", params.Decision)
	}
	if ms := params.AnswerMS; ms != nil && (*ms < 0 || *ms > MaxAnswerMS) {
		return nil, fmt.Errorf("agents: ConfirmToolParams.AnswerMS is %d, not from 0 to %d", *ms, MaxAnswerMS)
	}
	switch params.Surface {
	case "", SurfacePrompt, SurfaceNotification, SurfaceQueue, SurfaceBulk:
	default:
		return nil, fmt.Errorf("agents: ConfirmToolParams.Surface is %q, not one of the Surface constants", params.Surface)
	}
	payload := map[string]any{"decision": params.Decision}
	if params.ToolUseID != "" {
		payload["tool_use_id"] = params.ToolUseID
	}
	if params.ApprovalID != "" {
		payload["approval_id"] = params.ApprovalID
	}
	if params.Note != "" {
		payload["note"] = params.Note
	}
	if params.Remember != "" {
		payload["remember"] = params.Remember
	}
	if !params.howAnswered() {
		return c.send(ctx, id, EventUserToolConfirmation, payload, params.IdempotencyKey)
	}
	plain := maps.Clone(payload)
	if params.AnswerMS != nil {
		payload["answer_ms"] = *params.AnswerMS
	}
	if params.DetailsOpened != nil {
		payload["details_opened"] = *params.DetailsOpened
	}
	if params.SuggestionShown != nil {
		payload["suggestion_shown"] = *params.SuggestionShown
	}
	if params.Surface != "" {
		payload["surface"] = params.Surface
	}
	key := keyOr(params.IdempotencyKey)
	e, err := c.send(ctx, id, EventUserToolConfirmation, payload, key)
	var apiErr *latere.Error
	if err == nil || !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest || apiErr.Code != "invalid_request" {
		return e, err
	}
	// The server keeps the refusal under key and refuses the key with
	// another body, so the confirmation without the fields goes under a
	// key derived from it: a repeat of the whole call with the same key
	// sends the same two requests.
	return c.send(ctx, id, EventUserToolConfirmation, plain, key+".plain")
}

// SendToolResultParams is the result of a tool call your program ran.
type SendToolResultParams struct {
	// ToolUseID names the call, from its ToolUse. Required.
	ToolUseID string
	// Content is the result the agent reads.
	Content []ContentBlock
	// IsError reports that the call failed; Content then says how.
	IsError bool
	// IdempotencyKey makes a repeated result count once; one is generated
	// when it is empty.
	IdempotencyKey string
}

// SendToolResult answers a tool call your program runs, a ToolUse with
// Client set, which the session waits on with StopToolResult. The session
// resumes with the result, and SendToolResult returns the event the result
// became. It returns an error matching latere.ErrConflict when no call with
// that id is waiting.
func (c *Client) SendToolResult(ctx context.Context, id string, params *SendToolResultParams) (*Event, error) {
	if params == nil || params.ToolUseID == "" {
		return nil, errors.New("agents: SendToolResultParams.ToolUseID is required")
	}
	content := params.Content
	if content == nil {
		content = []ContentBlock{}
	}
	payload := map[string]any{"tool_use_id": params.ToolUseID, "content": content}
	if params.IsError {
		payload["is_error"] = true
	}
	return c.send(ctx, id, EventUserToolResult, payload, params.IdempotencyKey)
}

// send appends a user event to a session's log.
func (c *Client) send(ctx context.Context, id string, t EventType, payload map[string]any, key string) (*Event, error) {
	if id == "" {
		return nil, errNoID
	}
	var out Event
	req := &latere.Request{
		Method:         http.MethodPost,
		Path:           sessionPath(id, "/events"),
		Body:           map[string]any{"type": t, "payload": payload},
		IdempotencyKey: keyOr(key),
	}
	if err := c.cfg.Do(ctx, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// StreamEventsParams says where a stream of a session's log starts.
type StreamEventsParams struct {
	// FromSeq is the sequence to start at; zero starts at the first event.
	FromSeq int64
	// Deltas also yields the live fragments of a response as the agent
	// writes it, before the EventAgentMessage that records it.
	Deltas bool
}

// A StreamItem is one item of a session's stream: an event of its log, or,
// with StreamEventsParams.Deltas, a live fragment of a response.
type StreamItem struct {
	// Event is the log's event; nil for a delta.
	Event *Event
	// Delta is a live fragment; nil for an event.
	Delta *Delta
}

// A Delta is a live fragment of a response as the agent writes it. Deltas
// are not stored: the EventAgentMessage that follows holds the response.
type Delta struct {
	// Subagent names the subagent whose response it is; empty for the
	// session's own conversation.
	Subagent string `json:"subagent,omitempty"`
	// Turn is the turn the response belongs to.
	Turn int `json:"turn"`
	// Step is the step of the turn the response answers; a turn takes a
	// step for each request to the model.
	Step int `json:"step"`
	// Block is the index of the response's content block the text extends.
	Block int `json:"block"`
	// Kind is what the text is part of.
	Kind DeltaKind `json:"kind"`
	// Text continues the block.
	Text string `json:"text"`
	// Reset discards what the step's deltas carried so far: the response is
	// being written again.
	Reset bool `json:"reset,omitzero"`
}

// DeltaKind is what a Delta's text is part of.
type DeltaKind string

// The kinds of Delta.
const (
	// DeltaText continues a text block of the response.
	DeltaText DeltaKind = "text"
	// DeltaThinking continues a thinking block.
	DeltaThinking DeltaKind = "thinking"
	// DeltaToolInput continues a tool call's input as the model writes it.
	DeltaToolInput DeltaKind = "tool_input"
)

// StreamEvents returns an iterator over a session's log from
// params.FromSeq that waits for each new event, and ends after the event
// that ends the session, or at once when the session has ended and holds no
// event from there on. When the connection drops it reconnects and
// resumes after the last event it yielded, so no event is lost or repeated.
// Stop the loop, or end ctx, to stop following; either releases the
// connection at once.
func (c *Client) StreamEvents(ctx context.Context, id string, params *StreamEventsParams) iter.Seq2[StreamItem, error] {
	return func(yield func(StreamItem, error) bool) {
		if id == "" {
			yield(StreamItem{}, errNoID)
			return
		}
		q := url.Values{}
		if params != nil {
			if params.FromSeq > 0 {
				q.Set("from_seq", strconv.FormatInt(params.FromSeq, 10))
			}
			if params.Deltas {
				q.Set("deltas", "1")
			}
		}
		req := &latere.Request{Method: http.MethodGet, Path: sessionPath(id, "/stream"), Query: q}
		for frame, err := range c.cfg.Stream(ctx, req, endsSession) {
			if err != nil {
				yield(StreamItem{}, err)
				return
			}
			item, err := decodeFrame(frame)
			if !yield(item, err) || err != nil {
				return
			}
		}
	}
}

// decodeFrame reads one frame of a session's stream.
func decodeFrame(f latere.Frame) (StreamItem, error) {
	if f.Event == "delta" {
		var d Delta
		if err := json.Unmarshal(f.Data, &d, foreignJSON); err != nil {
			return StreamItem{}, fmt.Errorf("agents: decoding a delta: %w", err)
		}
		return StreamItem{Delta: &d}, nil
	}
	var e Event
	if err := json.Unmarshal(f.Data, &e, foreignJSON); err != nil {
		return StreamItem{}, fmt.Errorf("agents: decoding the event %s of a stream: %w", f.ID, err)
	}
	return StreamItem{Event: &e}, nil
}

// endsSession reports whether a frame is the event that ends its session,
// after which the API closes the stream.
func endsSession(f latere.Frame) bool {
	if f.Event != string(EventSessionStatus) {
		return false
	}
	var e struct {
		Payload SessionStatus `json:"payload"`
	}
	return json.Unmarshal(f.Data, &e, foreignJSON) == nil && e.Payload.Status == StatusEnded
}

// keyOr returns key, or a new idempotency key when it is empty.
func keyOr(key string) string {
	if key != "" {
		return key
	}
	return latere.NewIdempotencyKey()
}
