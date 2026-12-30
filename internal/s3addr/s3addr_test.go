package s3addr

import (
	"strings"
	"testing"
)

func TestCheck(t *testing.T) {
	cases := []struct {
		raw        string
		ok, warned bool
	}{
		{"https://x", true, false},
		{"https://x:9000/", true, false},
		{"http://127.0.0.1:9000", true, true},
		{"http://[::1]:9000", true, true},
		{"http://localhost:9000", true, true},
		{"http://192.168.1.5", true, true},
		{"http://10.0.0.1", true, true},
		{"http://example.com", false, false},
		{"http://8.8.8.8", false, false},
		{"ftp://x", false, false},
		{"x", false, false},
		{"", false, false},
		{"https://", false, false},
		{"https://:9000", false, false},
		{"https://CANARY-user:CANARY-pass@host", false, false},
		{"https://CANARY-user:CANARY-pass@host:bad", false, false},
		{"https://host/path", false, false},
		{"https://host?q=1", false, false},
		{"https://host?", false, false},
		{"https://host#f", false, false},
	}
	for _, c := range cases {
		warning, err := Check(c.raw)
		if (err == nil) != c.ok || (warning != "") != c.warned {
			t.Errorf("Check(%q) = %q, %v", c.raw, warning, err)
		}
		if err != nil && strings.Contains(err.Error(), "CANARY") {
			t.Errorf("Check repeats the input: %v", err)
		}
	}
}

func TestClean(t *testing.T) {
	for raw, want := range map[string]string{
		"  https://TEST-host/ ": "https://TEST-host",
		"https://TEST-host":     "https://TEST-host",
		" / ":                   "",
	} {
		if got := Clean(raw); got != want {
			t.Errorf("Clean(%q) = %q, want %q", raw, got, want)
		}
	}
}
