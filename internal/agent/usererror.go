package agent

// UserError pairs a user-facing (German) message with the technical cause.
// Error() returns only Msg, so the message stored on the job and shown in the
// UI never leaks SAP / proxy internals; Unwrap exposes Err so the boundary
// (the review-job goroutine) can log the real cause for operators.
type UserError struct {
	Msg string
	Err error
}

func (e *UserError) Error() string { return e.Msg }

func (e *UserError) Unwrap() error { return e.Err }
