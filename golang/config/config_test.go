package config

import (
	"strings"
	"testing"
)

func TestParseSize(t *testing.T) {
	cases := map[string]int{"25mb": 25 << 20, "512KB": 512 << 10, "1gb": 1 << 30, "100": 100, "": 7, "abc": 7, "-1mb": 7}
	for in, want := range cases {
		if got := ParseSize(in, 7); got != want {
			t.Errorf("ParseSize(%q)=%d want %d", in, got, want)
		}
	}
}

func TestParseProvisioners(t *testing.T) {
	hash := strings.Repeat("ab", 32)
	got := ParseProvisioners(" rs-:" + strings.ToUpper(hash) + " , rs:" + hash + ", x-:123, :" + hash + ", -:" + hash + ",,kasir_:" + hash)
	want := []Provisioner{{"rs-", hash}, {"kasir_", hash}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if got := ParseProvisioners(""); got != nil {
		t.Errorf("empty value gave %+v", got)
	}
}
