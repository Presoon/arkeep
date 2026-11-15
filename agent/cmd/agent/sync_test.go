package main

import (
	"slices"
	"testing"
)

func TestParseHubAddrs(t *testing.T) {
	cases := []struct {
		raw     string
		want    []string
		wantErr bool
	}{
		{raw: "", want: nil},
		{raw: "nas.example.com:22000", want: []string{"tcp://nas.example.com:22000"}},
		{raw: " 192.168.0.103:22000 , nas.tailnet.ts.net:22000,", want: []string{"tcp://192.168.0.103:22000", "tcp://nas.tailnet.ts.net:22000"}},
		{raw: "tcp://nas.example.com:22000", want: []string{"tcp://nas.example.com:22000"}},
		{raw: "nas.example.com", wantErr: true},
		{raw: "relay://nas.example.com:22067", wantErr: true},
	}
	for _, c := range cases {
		got, err := parseHubAddrs(c.raw)
		if (err != nil) != c.wantErr {
			t.Errorf("parseHubAddrs(%q) error = %v, wantErr %v", c.raw, err, c.wantErr)
			continue
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("parseHubAddrs(%q) = %v, want %v", c.raw, got, c.want)
		}
	}
}
