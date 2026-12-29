package runtime

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/arr"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/store"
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
		return r.imported(ctx, owner, event)
	}, r.log)
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if !authorize(request) {
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		receive.ServeHTTP(writer, request)
	}), nil
}

func (r *Runtime) imported(ctx context.Context, owner profile.Profile, event arr.WebhookEvent) error {
	if event.Kind != arr.WebhookImport && event.Kind != arr.WebhookImportComplete || event.DownloadID == "" {
		return nil
	}
	grabs, err := r.store.FindGrabsByLookupKey(ctx, event.DownloadID)
	if err != nil {
		return err
	}
	for _, snapshot := range grabs {
		st := snapshot.State
		live := st.Phase != grab.PhaseComplete && st.Phase != grab.PhaseFailed && st.Phase != grab.PhaseDeleting
		if live && strings.EqualFold(st.Admission.OwningArr, owner.Name) {
			r.send(st.ID, message{signal: signalNudge})
		}
	}
	item, found, err := r.importedItem(ctx, owner, event.DownloadID)
	if err != nil || !found {
		return err
	}
	if _, err = r.store.ClearUnreferenced(ctx, item.ID); err != nil {
		return err
	}
	r.changes.announce(LibraryChange{Changed: []string{item.ID}})
	return nil
}

func (r *Runtime) importedItem(
	ctx context.Context, owner profile.Profile, downloadID string,
) (store.LibraryItemSnapshot, bool, error) {
	for _, itemID := range slices.Compact([]string{downloadID, strings.ToLower(downloadID)}) {
		item, found, err := r.store.GetLibraryItem(ctx, itemID)
		if err != nil {
			return store.LibraryItemSnapshot{}, false, err
		}
		if !found {
			continue
		}
		publisher, known := r.config.Profiles.ByCategory(item.Category)
		return item, known && publisher.Name == owner.Name, nil
	}
	return store.LibraryItemSnapshot{}, false, nil
}
