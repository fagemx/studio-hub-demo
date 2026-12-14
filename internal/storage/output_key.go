package storage

import (
	"fmt"
	"strings"
)

// ValidateOutputKey checks a raw object key without normalizing traversal away.
func ValidateOutputKey(key, prefix string) error {
	if !strings.HasSuffix(prefix, "/") || !strings.HasPrefix(key, prefix) || len(key) <= len(prefix) ||
		strings.ContainsAny(key, "\\\x00\r\n") || strings.Contains(key, "..") {
		return fmt.Errorf("invalid output storage key")
	}
	for _, part := range strings.Split(key, "/") {
		if part == "" || part == "." {
			return fmt.Errorf("invalid output storage key")
		}
	}
	return nil
}
