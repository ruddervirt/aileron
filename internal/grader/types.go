// SPDX-License-Identifier: GPL-3.0-only

package grader

import (
	"fmt"
	"time"
)

// GradeMethod represents the method used to connect to a VM for grading.
type GradeMethod int

const (
	GradeMethodSerialWindows GradeMethod = iota
	GradeMethodSerialLinux
)

// ParseGradeMethod resolves the method string from a grade request. An empty
// or unknown value is a misconfiguration — callers must set one of the
// supported methods explicitly.
func ParseGradeMethod(s string) (GradeMethod, error) {
	switch s {
	case "SERIAL_WINDOWS":
		return GradeMethodSerialWindows, nil
	case "SERIAL_LINUX":
		return GradeMethodSerialLinux, nil
	default:
		return 0, fmt.Errorf("unknown grade method %q (supported: SERIAL_WINDOWS, SERIAL_LINUX)", s)
	}
}

func (m GradeMethod) String() string {
	switch m {
	case GradeMethodSerialWindows:
		return "SERIAL_WINDOWS"
	case GradeMethodSerialLinux:
		return "SERIAL_LINUX"
	default:
		return fmt.Sprintf("GradeMethod(%d)", int(m))
	}
}

// ParseDeadline parses the GRADE_DEADLINE value the controller sets on the
// grader Job (RFC 3339). An empty value means no deadline (the zero time).
func ParseDeadline(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid GRADE_DEADLINE %q: %w", s, err)
	}
	return t, nil
}
