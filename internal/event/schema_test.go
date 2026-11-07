package event

import "testing"

func TestSchemaVersion(t *testing.T) {
	known := []Type{
		TypePRDiscovered, TypeReviewRequested, TypeReviewRequestRemoved, TypeConvertedToDraft,
		TypeReadyForReview, TypeMerged, TypeClosed, TypeReopened, TypeBaseChanged,
		TypeBaseForcePushed, TypeReviewSubmitted, TypeReviewDismissed,
		TypeHeadChanged, TypeMergeabilityChanged, TypeCIChanged,
	}
	for _, typ := range known {
		if SchemaVersion(typ) < 1 {
			t.Errorf("SchemaVersion(%s) = %d", typ, SchemaVersion(typ))
		}
	}
	if v := SchemaVersion("no.such_type"); v != 0 {
		t.Errorf("SchemaVersion of an unknown type = %d, want 0", v)
	}
}
