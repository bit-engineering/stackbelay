// Package strutil holds small string helpers shared by several
// packages.
package strutil

import "strings"

// Tail returns the last part of s for error messages: trimmed, and
// shortened to the last 2000 bytes with a "..." marker when longer.
// The limit keeps a multi-megabyte stderr out of job logs and
// notifications.
func Tail(s string) string {
	s = strings.TrimSpace(s)
	const max = 2000
	if len(s) > max {
		return "..." + s[len(s)-max:]
	}
	return s
}
