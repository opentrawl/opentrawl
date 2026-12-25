package twitter

import (
	"testing"

	"github.com/opentrawl/opentrawl/twitter/internal/store"
)

func TestOpenedPostLeavesOutWhatTheArchiveDoesNotKnow(t *testing.T) {
	for _, field := range openedPostDetailPresentation(store.OpenedTweet{}, "").GetFieldsInDisplayOrder() {
		if field.GetFieldValue().GetTypedValue() == nil {
			t.Errorf("field %q has no value, which the Mac app rejects", field.GetFieldDisplayName())
		}
	}
}
