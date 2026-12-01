package main

import (
	"reflect"
	"testing"
)

func TestNormalizeArgs(t *testing.T) {
	cases := []struct {
		in   []string
		want []string
	}{
		{[]string{"cc-team", "-config", "/etc/cc-team/config.yaml"}, []string{"cc-team", "-config", "/etc/cc-team/config.yaml"}},
		{[]string{"cc-team", "cc-team", "-config", "/etc/cc-team/config.yaml"}, []string{"cc-team", "-config", "/etc/cc-team/config.yaml"}},
		{[]string{"/usr/local/bin/cc-team", "/usr/local/bin/cc-team", "-config", "/etc/cc-team/config.yaml"}, []string{"/usr/local/bin/cc-team", "-config", "/etc/cc-team/config.yaml"}},
	}
	for _, c := range cases {
		if got := normalizeArgs(c.in); !reflect.DeepEqual(got, c.want) {
			t.Fatalf("normalizeArgs(%v)=%v want %v", c.in, got, c.want)
		}
	}
}
