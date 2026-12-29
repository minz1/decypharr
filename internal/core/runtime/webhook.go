package runtime

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/arr"
	"github.com/sirrobot01/decypharr/internal/core/grab"
)

func (r *Runtime) ImportWebhook(
	profileName string, authorize func(request *http.Request) bool,
) (http.Handler, error) {
	owner, known := r.config.Profiles.ByName(profileName)
	if !known || owner.Arr == nil || !owner.Arr.ImportWebhook {
		return nil, fmt.Errorf("import webhook: profile %q does not take one", profileName)
	}
	if authorize == nil {
		return nil, errors.New("import webhook: an authorization check is required")
	}
	receive := arr.NewWebhookHandler(func(ctx context.Context, event arr.WebhookEvent) error {
		return r.imported(ctx, owner.Name, event)
	}, r.log)
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if !authorize(request) {
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		receive.ServeHTTP(writer, request)
	}), nil
}

func (r *Runtime) imported(ctx context.Context, owner string, event arr.WebhookEvent) error {
	if event.Kind != arr.WebhookImport && event.Kind != arr.WebhookImportComplete || event.DownloadID == "" {
		return nil
	}
	found, err := r.store.FindGrabsByLookupKey(ctx, event.DownloadID)
	if err != nil {
		return err
	}
	itemIDs := map[string]bool{}
	for _, snapshot := range found {
		st := snapshot.State
		if !strings.EqualFold(st.Admission.OwningArr, owner) {
			continue
		}
		itemIDs[st.LookupKey] = true
		if st.Phase != grab.PhaseComplete && st.Phase != grab.PhaseFailed {
			r.send(st.ID, message{signal: signalNow})
		}
	}
	var refreshed []string
	for itemID := range itemIDs {
		if _, err = r.store.ClearUnreferenced(ctx, itemID); err != nil {
			return err
		}
		refreshed = append(refreshed, itemID)
	}
	if len(refreshed) > 0 {
		r.changes.announce(LibraryChange{Changed: refreshed})
	}
	return nil
}
