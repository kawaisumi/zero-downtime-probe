//go:build !linux

package chaos

import "testing"

func silentAddr(t *testing.T) string {
	t.Skip("other systems refuse connections when the queue is full")
	return ""
}
