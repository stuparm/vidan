package job

import (
	"testing"

	"github.com/stuparm/vidan/internal/config"
)

// TestScopeText: a skip note names label rules by name and values, tag
// rules by their tags.
func TestScopeText(t *testing.T) {
	got := ScopeText([]config.LabelRule{
		{Name: "deployment", Labels: []string{"deployment"}, Values: []string{"prod", "eu"}},
		{Name: "matching", Tags: []string{"Area/Server", "bug"}},
		{ExcludeTags: []string{"Duplicate"}},
	})
	if want := "deployment prod, eu · tag Area/Server, bug · no tag Duplicate"; got != want {
		t.Errorf("ScopeText = %q, want %q", got, want)
	}
}
