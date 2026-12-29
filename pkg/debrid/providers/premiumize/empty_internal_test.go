package premiumize

import (
	"net/http"
	"testing"
)

func TestAnEmptySuccessBodyIsAnErrorAndKeepsTheCache(t *testing.T) {
	t.Parallel()
	pm := newAPIProvider(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	pm.transferFiles.Store("cached", transferTree{})
	if transfers, err := pm.listTransfers(t.Context()); err == nil {
		t.Fatalf("transfers = %v, want an error", transfers)
	}
	if _, ok := pm.transferFiles.Load("cached"); !ok {
		t.Fatal("an empty reply evicted the cached files")
	}
	if _, err := pm.itemDetails(t.Context(), pm.client, "1"); err == nil {
		t.Fatal("empty item details were accepted")
	}
}
