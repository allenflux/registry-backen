package config

import "testing"

func TestParseNodePackBaseURL(t *testing.T) {
	for _, raw := range []string{"cdn.example.test", "//cdn.example.test/path", "file:///packs", "https://:443", "https://user@cdn.example.test", "https://cdn.example.test/?key=secret", "https://cdn.example.test/#frag"} {
		if _, err := ParseNodePackBaseURL(raw); err == nil {
			t.Errorf("accepted invalid node pack base %q", raw)
		}
	}
	if base, err := ParseNodePackBaseURL(""); err != nil || base != nil {
		t.Errorf("empty base = %v, %v; want unconfigured", base, err)
	}
}
