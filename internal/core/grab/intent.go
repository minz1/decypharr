package grab

import (
	"cmp"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
)

type IntentKind string

const (
	IntentArrFail        IntentKind = "arr_fail"
	IntentProviderDelete IntentKind = "provider_delete"
	IntentDirCleanup     IntentKind = "dir_cleanup"
	IntentArrReacquire   IntentKind = "arr_reacquire"
)

const orphanKey = "orphan"

type Intent struct {
	Kind             IntentKind             `json:"kind"`
	GrabID           string                 `json:"grab_id,omitempty"`
	ItemID           string                 `json:"item_id,omitempty"`
	FileID           string                 `json:"file_id,omitempty"`
	Occurrence       string                 `json:"occurrence,omitempty"`
	FailureSeq       int                    `json:"failure_seq,omitempty"`
	Arr              string                 `json:"arr,omitempty"`
	Provider         string                 `json:"provider,omitempty"`
	DownloadID       string                 `json:"download_id,omitempty"`
	ReleaseName      string                 `json:"release_name,omitempty"`
	DownloadDir      string                 `json:"download_dir,omitempty"`
	Placement        PlacementRef           `json:"placement"`
	PlacementAddedAt time.Time              `json:"placement_added_at,omitzero"`
	LibraryPlacement PlacementKey           `json:"library_placement"`
	Verdict          outcome.ReleaseVerdict `json:"verdict"`
	Reason           string                 `json:"reason"`
}

func DeleteLibraryPlacement(itemID, occurrence string, placement PlacementKey, reason string) Intent {
	return Intent{
		Kind: IntentProviderDelete, ItemID: itemID, Occurrence: occurrence, Provider: placement.Provider,
		LibraryPlacement: placement, Reason: readable(reason),
	}
}

func DeleteOrphanPlacement(grabID string, placement PlacementKey, reason string) Intent {
	return Intent{
		Kind: IntentProviderDelete, GrabID: grabID, Provider: placement.Provider,
		LibraryPlacement: placement, Reason: readable(reason),
	}
}

func ReacquireLibraryFile(arr, provider, itemID, fileID, occurrence, reason string) Intent {
	return Intent{
		Kind: IntentArrReacquire, ItemID: itemID, FileID: fileID, Occurrence: occurrence, Arr: arr,
		Provider: provider, Reason: readable(reason),
	}
}

func (i Intent) Target() PlacementKey {
	if i.Placement.Named() {
		return i.Placement.Key()
	}
	return i.LibraryPlacement
}

func (i Intent) Validate() error {
	var complete bool
	switch i.Kind {
	case IntentArrFail:
		complete = i.GrabID != "" && i.FailureSeq > 0 && i.Arr != "" && i.DownloadID != "" && i.Occurrence == ""
	case IntentProviderDelete:
		complete = i.validDelete()
	case IntentDirCleanup:
		complete = i.GrabID != "" && i.DownloadDir != "" && i.Occurrence == ""
	case IntentArrReacquire:
		complete = i.ItemID != "" && i.FileID != "" && i.Occurrence != "" && i.Arr != ""
	default:
		return fmt.Errorf("unknown intent kind %q", i.Kind)
	}
	if !complete {
		return fmt.Errorf("incomplete %s intent for grab %q, item %q", i.Kind, i.GrabID, i.ItemID)
	}
	if i.Verdict.Kind() != outcome.VerdictNone && i.Kind != IntentArrFail && i.Kind != IntentProviderDelete {
		return errors.New("a verdict on the release belongs to no " + string(i.Kind) + " intent")
	}
	return nil
}

func (i Intent) validDelete() bool {
	switch {
	case i.Placement.Named():
		return i.GrabID != "" && i.ItemID == "" && i.Occurrence == "" && i.LibraryPlacement == (PlacementKey{})
	case i.ItemID != "":
		return i.GrabID == "" && i.Occurrence != "" && i.LibraryPlacement.Named()
	}
	return i.GrabID != "" && i.Occurrence == "" && i.LibraryPlacement.Named()
}

func (i Intent) DedupeKey() string {
	key := i.LibraryPlacement
	switch i.Kind {
	case IntentArrFail:
		return dedupeKey(i.Kind, i.GrabID, i.FailureSeq)
	case IntentProviderDelete:
		switch {
		case i.Placement.Named():
			return dedupeKey(i.Kind, i.GrabID, i.Placement.AttemptID())
		case i.ItemID == "":
			return dedupeKey(i.Kind+":"+orphanKey, i.GrabID, key.Provider, key.AccountID, key.ProviderTorrentID)
		}
		return dedupeKey(i.Kind, i.ItemID, i.Occurrence, key.Provider, key.AccountID, key.ProviderTorrentID)
	case IntentDirCleanup:
		return dedupeKey(i.Kind, i.GrabID)
	case IntentArrReacquire:
		return dedupeKey(i.Kind, i.ItemID, i.FileID, i.Occurrence)
	}
	return ""
}

func dedupeKey(kind IntentKind, parts ...any) string {
	key := []string{string(kind)}
	for _, part := range parts {
		text := fmt.Sprint(part)
		if text == orphanKey || strings.ContainsAny(text, `:"`) {
			text = fmt.Sprintf("%q", text)
		}
		key = append(key, text)
	}
	return strings.Join(key, ":")
}

func (i Intent) TargetBucket() string {
	switch i.Kind {
	case IntentArrFail, IntentArrReacquire:
		return i.Arr + ":" + cmp.Or(i.Provider, "local")
	case IntentProviderDelete:
		return i.Target().Bucket()
	case IntentDirCleanup:
		return "filesystem"
	}
	return ""
}
