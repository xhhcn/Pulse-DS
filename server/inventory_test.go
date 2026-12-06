package main

import "testing"

func TestCacheText(t *testing.T) {
	for _, c := range []struct {
		size string
		n    int
		want string
	}{
		{"8192K", 0, "8 MiB"},
		{"8192K", 1, "8 MiB"},
		{"28160K", 1, "27.5 MiB"},
		{"16384K", 8, "128 MiB (8 × 16 MiB)"},
		{"32768K", 2, "64 MiB (2 × 32 MiB)"},
		{"512K", 0, "512 KiB"},
		{"odd", 2, "odd"},
	} {
		if got := cacheText(c.size, c.n); got != c.want {
			t.Errorf("cacheText(%q, %d) = %q, want %q", c.size, c.n, got, c.want)
		}
	}
}
