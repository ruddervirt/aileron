// SPDX-License-Identifier: GPL-3.0-only

package ws

import "time"

const (
	// Shared string values.
	osLinux   = "linux"
	osWindows = "windows"
)

// defaultGradeBudget bounds the result wait of a grade whose caller passes
// no deadline (the zero time).
const defaultGradeBudget = 9 * time.Minute

// gradeDeadline returns deadline, or now plus defaultGradeBudget when the
// caller passed none. The grader Job passes a deadline a little before its
// activeDeadlineSeconds, so the grader always stops first and reports its
// own error (with the console scrollback) instead of being killed.
func gradeDeadline(deadline time.Time) time.Time {
	if deadline.IsZero() {
		return time.Now().Add(defaultGradeBudget)
	}
	return deadline
}
