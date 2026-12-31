package util

import "strings"

// FirstNonEmpty returns the first value that is not blank, without surrounding space.
func FirstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}
