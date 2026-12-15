package event

// SchemaVersion returns the payload schema version producers write for t. It
// is 0 for a type this build does not know, which Validate rejects, so a
// forgotten type fails when it is appended.
func SchemaVersion(t Type) int {
	switch t {
	case TypePRDiscovered,
		TypeReviewRequested, TypeReviewRequestRemoved,
		TypeConvertedToDraft, TypeReadyForReview,
		TypeMerged, TypeClosed, TypeReopened,
		TypeBaseChanged, TypeBaseForcePushed,
		TypeReviewDismissed,
		TypeHeadChanged, TypeMergeabilityChanged, TypeCIChanged,
		TypeFindingReported, TypeSectionReported,
		TypeCommentPosted,
		TypeNotificationCreated, TypeNotificationDismissed,
		TypeItemSeen, TypeItemChanged, TypeItemGone,
		TypeJobQueued, TypeJobSkipped, TypeJobStarted, TypeJobFinished,
		TypeStageFinished, TypeDeliveryStarted, TypeDeliveryFinished, TypeFixPushed, TypeFixStarted, TypeFixFinished,
		TypeAskReceived, TypeReviewAsked:
		return 1
	case TypeReviewSubmitted:
		return 2 // 2: on_behalf_of
	case TypeRunStarted:
		return 2 // 2: the engine's decision under decision; review
	case TypeRunFinished:
		return 2 // 2: what the reviewer's session cost and returned
	}
	return 0
}
