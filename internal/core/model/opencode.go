package model

// OpenCodeCounter is session-level evidence, never a request. A blocked
// observation suspends use of an older counter without deleting any facts.
type OpenCodeCounter struct {
	SessionID string
	Tokens    TokenCounts
	Blocked   bool
}
