package arr

import (
	"slices"
	"testing"
	"time"
)

func TestManyWebhookIDsAreDeduplicatedInLinearTime(t *testing.T) {
	t.Parallel()
	const distinct = 500_000
	payload := webhookPayload{Episodes: make([]webhookMedia, 0, 2*distinct)}
	want := make([]int, 0, distinct)
	for id := distinct; id > 0; id-- {
		payload.Episodes = append(payload.Episodes, webhookMedia{ID: id}, webhookMedia{ID: distinct})
		want = append(want, id)
	}
	started := time.Now()
	got := payload.mediaIDs()
	if elapsed := time.Since(started); elapsed > 20*time.Second {
		t.Errorf("deduplicating took %v", elapsed)
	}
	if !slices.Equal(got, want) {
		t.Errorf("kept %d ids, want %d in the order first seen", len(got), len(want))
	}
}
