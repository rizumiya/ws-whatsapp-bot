package config

import "testing"

func TestParseSize(t *testing.T) {
	cases := map[string]int{"25mb": 25 << 20, "512KB": 512 << 10, "1gb": 1 << 30, "100": 100, "": 7, "abc": 7, "-1mb": 7}
	for in, want := range cases {
		if got := ParseSize(in, 7); got != want {
			t.Errorf("ParseSize(%q)=%d want %d", in, got, want)
		}
	}
}
