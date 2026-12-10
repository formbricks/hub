// Package jobqueue owns the shared River scheduling state policy.
package jobqueue

import "github.com/riverqueue/river/rivertype"

// InFlightStates coalesces available, executing and delayed work, never completed work.
func InFlightStates() []rivertype.JobState {
	return []rivertype.JobState{
		rivertype.JobStateAvailable,
		rivertype.JobStatePending,
		rivertype.JobStateRetryable,
		rivertype.JobStateRunning,
		rivertype.JobStateScheduled,
	}
}
