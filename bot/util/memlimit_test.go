package util

import (
	"os"
	"path/filepath"
	"testing"
)

func TestContainerMemoryLimit(t *testing.T) {
	for name, tc := range map[string]struct {
		content string
		want    int64
	}{
		"limited":      {"536870912\n", 512 << 20},
		"v2 unlimited": {"max\n", 0},
		"v1 unlimited": {"9223372036854771712\n", 0},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, "limit")
			if err := os.WriteFile(file, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := containerMemoryLimit([]string{filepath.Join(dir, "missing"), file}); got != tc.want {
				t.Fatalf("limit = %d, want %d", got, tc.want)
			}
		})
	}
	if got := containerMemoryLimit(nil); got != 0 {
		t.Fatalf("limit without cgroup files = %d", got)
	}
}
