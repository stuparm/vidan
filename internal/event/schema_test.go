package event

import "testing"

func TestSchemaVersion(t *testing.T) {
	// Pinned: changing a version is a decision, and readers must handle every
	// version ever written.
	want := map[Type]int{
		TypePRDiscovered: 1, TypeReviewRequested: 1, TypeReviewRequestRemoved: 1, TypeConvertedToDraft: 1,
		TypeReadyForReview: 1, TypeMerged: 1, TypeClosed: 1, TypeReopened: 1, TypeBaseChanged: 1,
		TypeBaseForcePushed: 1, TypeReviewSubmitted: 2, TypeReviewDismissed: 1,
		TypeHeadChanged: 1, TypeMergeabilityChanged: 1, TypeCIChanged: 1,
		TypeRunStarted: 2, TypeRunFinished: 2, TypeFindingReported: 1, TypeSectionReported: 1,
		TypeCommentPosted: 1, TypeNotificationCreated: 1, TypeNotificationDismissed: 1,
	}
	for typ, v := range want {
		if got := SchemaVersion(typ); got != v {
			t.Errorf("SchemaVersion(%s) = %d, want %d", typ, got, v)
		}
	}
	if v := SchemaVersion("no.such_type"); v != 0 {
		t.Errorf("SchemaVersion of an unknown type = %d, want 0", v)
	}
}
