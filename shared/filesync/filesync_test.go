package filesync

import (
	"strings"
	"testing"
)

func TestValidatePath(t *testing.T) {
	cases := []struct {
		path string
		ok   bool
	}{
		{"/data/files", true},
		{`C:\Users\me\files`, true},
		{"D:/projects", true},
		{"", false},
		{"relative/dir", false},
		{" /data", false},
		{"/data/../etc", false},
		{`C:\data\..\Windows`, false},
		{"/" + strings.Repeat("a", pathMaxLen), false},
	}
	for _, c := range cases {
		if err := ValidatePath(c.path); (err == nil) != c.ok {
			t.Errorf("ValidatePath(%q) = %v, want ok=%v", c.path, err, c.ok)
		}
	}
}

func TestValidateIgnorePatterns(t *testing.T) {
	cases := []struct {
		patterns []string
		ok       bool
	}{
		{nil, true},
		{[]string{"node_modules", "(?d).DS_Store", "// comment", "!keep.txt"}, true},
		{[]string{""}, false},
		{[]string{"a\nb"}, false},
		{[]string{"#include /etc/passwd"}, false},
		{[]string{" #include other"}, false},
		{[]string{strings.Repeat("a", patternMaxLen+1)}, false},
	}
	for _, c := range cases {
		if err := ValidateIgnorePatterns(c.patterns); (err == nil) != c.ok {
			t.Errorf("ValidateIgnorePatterns(%q) = %v, want ok=%v", c.patterns, err, c.ok)
		}
	}
}

func TestValidateDeviceIDAndHubAddress(t *testing.T) {
	if err := ValidateDeviceID("IFMLDR4-V5KQ6UN-LNL2ESE-XBAAGKI-YPNWRJA-SCV2QAA-L44ARII-RMWXWAX"); err != nil {
		t.Errorf("valid device ID rejected: %v", err)
	}
	for _, id := range []string{"", "IFMLDR4", "ifmldr4-v5kq6un-lnl2ese-xbaagki-ypnwrja-scv2qaa-l44arii-rmwxwax"} {
		if ValidateDeviceID(id) == nil {
			t.Errorf("device ID %q accepted", id)
		}
	}
	for _, addr := range []string{"tcp://hub.example.com:22000", "tcp://192.168.0.103:22000", "tcp://[fd7a::1]:22000"} {
		if err := ValidateHubAddress(addr); err != nil {
			t.Errorf("hub address %q rejected: %v", addr, err)
		}
	}
	for _, addr := range []string{"", "hub:22000", "relay://hub:22067", "dynamic", "tcp://hub", "tcp://hub:22000/x"} {
		if ValidateHubAddress(addr) == nil {
			t.Errorf("hub address %q accepted", addr)
		}
	}
}

func TestPathsOverlap(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"/data/docs", "/data/docs", true},
		{"/data/docs", "/data/docs/.", true},
		{"/data/docs", "/data//docs/", true},
		{"/data/docs", "/data/docs/sub", true},
		{"/data/docs/sub", "/data/docs", true},
		{"/data/docs", "/data/docs2", false},
		{"/data/docs", "/data/Docs", false},
		{`C:\Users\me\docs`, `c:/users/ME/docs/`, true},
		{`C:\Users\me\docs`, `C:\Users\me\docs\sub`, true},
		{`C:\Users\me\docs`, `D:\Users\me\docs`, false},
	}
	for _, c := range cases {
		if got := PathsOverlap(c.a, c.b); got != c.want {
			t.Errorf("PathsOverlap(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestValidateMode(t *testing.T) {
	for _, m := range []string{ModeSendReceive, ModeSendOnly, ModeReceiveOnly} {
		if err := ValidateMode(m); err != nil {
			t.Errorf("mode %q rejected: %v", m, err)
		}
	}
	if ValidateMode("receiveencrypted") == nil {
		t.Error("a hub-only folder type was accepted as a spoke mode")
	}
}
