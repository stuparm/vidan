package outbound

import "testing"

func TestForbidden(t *testing.T) {
	for _, tt := range []struct {
		s     string
		words []string
		want  string
	}{
		{"a plain report", nil, ""},
		{"by vidan", nil, "vidan"},
		{"by VIDAN", nil, "vidan"},
		{"~/.local/state/vidan/runs", nil, "vidan"},
		{"VIDAN_AT", nil, "vidan"},
		{"vi​dan", nil, "vidan"},
		{"vi⁠dan", nil, "vidan"},
		{"the Acme plan", []string{"acme"}, "acme"},
		{"the plan", []string{" ", ""}, ""},
	} {
		got, found := Forbidden(tt.s, tt.words...)
		if got != tt.want || found != (tt.want != "") {
			t.Errorf("Forbidden(%q, %q) = %q, %v; want %q", tt.s, tt.words, got, found, tt.want)
		}
	}
}
