package main

import "testing"

func TestParsePR(t *testing.T) {
	repo, number, err := parsePR("acme/api#42")
	if err != nil || repo != "acme/api" || number != 42 {
		t.Fatalf(`parsePR("acme/api#42") = %q, %d, %v`, repo, number, err)
	}
	for _, bad := range []string{"", "acme/api", "acme#42", "/api#42", "acme/#42", "acme/api/x#42", "acme/api#", "acme/api#0", "acme/api#x"} {
		if _, _, err := parsePR(bad); err == nil {
			t.Errorf("parsePR(%q) accepted invalid input", bad)
		}
	}
}
