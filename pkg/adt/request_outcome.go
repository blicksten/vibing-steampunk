package adt

import (
	"context"
	"sync"
	"time"
)

// Auth is what the transport knows about the logon of one call.
type Auth string

const (
	// AuthConfirmed means the transport has direct proof of the logon.
	AuthConfirmed Auth = "confirmed"
	// AuthRefused means the server answered 401 during the call.
	AuthRefused Auth = "refused"
	// AuthUnknown means there is no proof either way.
	AuthUnknown Auth = "unknown"
)

// Operation is what the transport knows about whether the request reached the server.
type Operation string

const (
	// OperationNotSent means the request is proven not to have reached the server.
	OperationNotSent Operation = "not_sent"
	// OperationUnknown means the server may or may not have received the request.
	OperationUnknown Operation = "unknown"
)

// Stage is where in the exchange a transport failure happened.
type Stage string

const (
	// StageConnect is a failure while dialling the server.
	StageConnect Stage = "connect"
	// StageAwaitingHeaders is a failure after the request was written and before response headers arrived.
	StageAwaitingHeaders Stage = "awaiting_headers"
	// StageReadingResponse is a failure while reading the response body.
	StageReadingResponse Stage = "reading_response"
)

// RequestOutcome describes a failed ADT call. It holds no URL, header, body or credential.
type RequestOutcome struct {
	Auth       Auth      `json:"auth"`
	Operation  Operation `json:"operation"`
	Stage      Stage     `json:"stage,omitempty"`
	DurationMs int64     `json:"durationMs"`
}

// OutcomeError wraps an error with its RequestOutcome. Error() returns the wrapped text unchanged.
type OutcomeError struct {
	Outcome RequestOutcome
	Err     error
}

func (e *OutcomeError) Error() string {
	return e.Err.Error()
}

func (e *OutcomeError) Unwrap() error {
	return e.Err
}

// Operation evidence. One ADT call is one operation: its request, the CSRF
// fetch in front of it and every retry share one outcomeRecord. Only the
// attempts that carry the operation itself (request and retryRequest, never a
// CSRF probe and never the identity preflight) count. The operation is
// not_sent only on the evidence in this table; anything else is unknown.
//
//	| Evidence for every operation attempt of the call            | Operation |
//	|-------------------------------------------------------------|-----------|
//	| the call failed before any operation attempt was dispatched | not_sent  |
//	|   (URL, CSRF fetch, identity pin, or a context-gate wait    |           |
//	|   after a 401; alone, a gate wait carries no outcome)       |           |
//	| a dispatched attempt on a real *http.Transport failed with  | not_sent  |
//	|   httptrace ConnectDone carrying an error and no GotConn    |           |
//	| any attempt got a connection (GotConn) or a response        | unknown   |
//	| any attempt went through another RoundTripper or HTTPDoer   | unknown   |
//	|   (StdioTransport, a test double, a failing RoundTripper)   |           |
//	| any attempt failed without ConnectDone error (DNS, proxy,   | unknown   |
//	|   cancellation before the dial finished)                    |           |
//
// Once one attempt counts as dispatched, the operation stays unknown for the
// rest of the call.
//
// Auth is refused when any request of the call (an operation attempt, a CSRF
// HEAD or GET probe, or this call's own identity preflight) got a 401, and when
// the call was held back because an earlier one got it for the same password
// (see basicLogon); such a call is not_sent. The
// status is read as soon as the headers arrive, before the body is read, and
// the refusal stays when a later step fails. Anything else is unknown: the
// transport has no direct proof of the logon of one account, so no path sets
// confirmed.
//
// The identity preflight is not the operation: no trace event of its requests
// is counted. A request the pin holds back (a failed preflight, a refusal
// cached by an earlier call) ends the call without a stage. Requests under the preflight
// never open a record of their own, so the error the pin caches is never an
// *OutcomeError and a later call never carries an earlier call's outcome.

// outcomeKey carries a call's *outcomeRecord in its context.
type outcomeKey struct{}

// operationAttemptKey marks the context of a request that carries the
// operation itself, as opposed to a CSRF probe sent on its behalf.
type operationAttemptKey struct{}

func withOperationAttempt(ctx context.Context) context.Context {
	return context.WithValue(ctx, operationAttemptKey{}, true)
}

func isOperationAttempt(ctx context.Context) bool {
	v, _ := ctx.Value(operationAttemptKey{}).(bool)
	return v
}

// outcomeRecord is what one ADT call has seen so far: its request, the CSRF
// fetch and every retry share it. Trace hooks may run on other goroutines, so
// every field is read and written under mu. All methods accept a nil record.
type outcomeRecord struct {
	start time.Time

	mu         sync.Mutex
	saw401     bool  // some request of the call was answered 401
	failed     bool  // a request of the call ended in a transport failure
	stage      Stage // where the last such failure happened; empty when unknown
	dispatched bool  // some operation attempt may have reached the server
}

func newOutcomeRecord() *outcomeRecord {
	return &outcomeRecord{start: time.Now()}
}

func withOutcome(ctx context.Context, rec *outcomeRecord) context.Context {
	return context.WithValue(ctx, outcomeKey{}, rec)
}

func outcomeFrom(ctx context.Context) *outcomeRecord {
	rec, _ := ctx.Value(outcomeKey{}).(*outcomeRecord)
	return rec
}

func (r *outcomeRecord) note401() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.saw401 = true
	r.mu.Unlock()
}

func (r *outcomeRecord) noteFailure(stage Stage) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.failed, r.stage = true, stage
	r.mu.Unlock()
}

// notePreflightFailure records that the identity pin held a request of the
// call back: its preflight failed, or a refusal cached by an earlier call
// applied. Nothing of that request was sent, so the call fails without a
// stage.
func (r *outcomeRecord) notePreflightFailure() {
	r.noteFailure("")
}

// noteDispatched records that an operation attempt may have reached the
// server. It is never undone.
func (r *outcomeRecord) noteDispatched() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.dispatched = true
	r.mu.Unlock()
}

// wrap puts the outcome on err when the call ended in a transport failure or
// saw a 401; any other error, a complete non-401 answer among them, is
// returned as it is. A 401 anywhere in the call makes auth refused.
func (r *outcomeRecord) wrap(err error) error {
	if r == nil || err == nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.saw401 && !r.failed {
		return err
	}
	out := RequestOutcome{
		Auth:       AuthUnknown,
		Operation:  OperationUnknown,
		DurationMs: time.Since(r.start).Milliseconds(),
	}
	if !r.dispatched {
		out.Operation = OperationNotSent
	}
	if r.failed {
		out.Stage = r.stage
	}
	if r.saw401 {
		out.Auth = AuthRefused
	}
	return &OutcomeError{Outcome: out, Err: err}
}
