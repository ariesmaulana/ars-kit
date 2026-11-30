package workflow

import (
	"encoding/json"
	"time"
)

// Entity is one persisted row of the workflow_job queue.
type Entity struct {
	ID            int64
	WorkflowName  string
	TraceID       string
	Payload       json.RawMessage
	Status        Status
	CurrentStep   string
	RetryCount    int
	LastError     string
	LockedAt      *time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
	NextAttemptAt *time.Time

	// LockVersion is the fencing token for this claim. It is incremented by
	// every acquire and must be presented to every outcome write. A stale
	// value means another worker owns the job now, and the write is rejected.
	LockVersion int
}
