package config

import "testing"

func TestParseNodePackCacheMaxGiB(t *testing.T) {
	for raw, want := range map[string]int64{"": 10 << 30, "1": 1 << 30, "20": 20 << 30} {
		got, err := ParseNodePackCacheMaxGiB(raw)
		if err != nil || got != want {
			t.Fatalf("ParseNodePackCacheMaxGiB(%q) = %d, %v, want %d", raw, got, err, want)
		}
	}
	for _, raw := range []string{"-1", "0", "10GB", "1.5", "8589934592"} {
		if _, err := ParseNodePackCacheMaxGiB(raw); err == nil {
			t.Fatalf("ParseNodePackCacheMaxGiB(%q) accepted an invalid capacity", raw)
		}
	}
}
