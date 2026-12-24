package main

import "testing"

func TestParseSize(t *testing.T) {
	for s, want := range map[string]int64{"512": 512, "1k": 1 << 10, "64G": 64 << 30, "2TiB": 2 << 40, "10mb": 10 << 20} {
		if n, err := parseSize(s); err != nil || n != want {
			t.Errorf("%s = %d, %v", s, n, err)
		}
	}
	for _, s := range []string{"", "G", "-1G", "0", "1.5G", "99999999T", "disk.vhdx"} {
		if n, err := parseSize(s); err == nil {
			t.Errorf("%q = %d", s, n)
		}
	}
}
