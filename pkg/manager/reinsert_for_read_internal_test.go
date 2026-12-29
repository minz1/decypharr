package manager

import "testing"

func TestAReadsReinsertHandsBackTheStoredPlacement(t *testing.T) {
	t.Parallel()
	client := &healProvider{}
	h := newHealHarness(t, client)
	m := h.fixer.manager
	m.fixer = h.fixer
	held := h.entry.Clone()

	first, err := m.reinsertForRead(t.Context(), h.entry)
	if err != nil || first.ActiveProvider != "remaining" {
		t.Fatalf("reinsertForRead = %+v, %v; want the new placement", first, err)
	}
	submits := client.submissions

	second, err := m.reinsertForRead(t.Context(), held)
	if err != nil || second.ActiveProvider != "remaining" {
		t.Fatalf("reinsertForRead with a stale copy = %+v, %v; want the new placement", second, err)
	}
	if n := client.submissions; n != submits {
		t.Fatalf("submissions = %d, want still %d", n, submits)
	}
}
