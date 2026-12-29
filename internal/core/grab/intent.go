package grab

import (
	"cmp"
	"errors"
	"fmt"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
)

type IntentKind string

const (
	IntentArrFail        IntentKind = "arr_fail"
	IntentProviderDelete IntentKind = "provider_delete"
	IntentDirCleanup     IntentKind = "dir_cleanup"
	IntentArrReacquire   IntentKind = "arr_reacquire"
)

type Intent struct {
	Kind             IntentKind             `json:"kind"`
	GrabID           string                 `json:"grab_id,omitempty"`
	ItemID           string                 `json:"item_id,omitempty"`
	FileID           string                 `json:"file_id,omitempty"`
	FailureSeq       int                    `json:"failure_seq,omitempty"`
	Arr              string                 `json:"arr,omitempty"`
	Provider         string                 `json:"provider,omitempty"`
	DownloadID       string                 `json:"download_id,omitempty"`
	ReleaseName      string                 `json:"release_name,omitempty"`
	DownloadDir      string                 `json:"download_dir,omitempty"`
	Placement        PlacementRef           `json:"placement"`
	LibraryPlacement PlacementKey           `json:"library_placement"`
	Verdict          outcome.ReleaseVerdict `json:"verdict"`
	Reason           string                 `json:"reason"`
}

func DeleteLibraryPlacement(itemID string, placement PlacementKey, reason string) Intent {
	return Intent{
		Kind: IntentProviderDelete, ItemID: itemID, Provider: placement.Provider,
		LibraryPlacement: placement, Reason: readable(reason),
	}
}

func ReacquireLibraryFile(arr, provider, itemID, fileID, reason string) Intent {
	return Intent{
		Kind:     IntentArrReacquire,
		ItemID:   itemID,
		FileID:   fileID,
		Arr:      arr,
		Provider: provider,
		Reason:   readable(reason),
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
		complete = i.GrabID != "" && i.FailureSeq > 0 && i.Arr != "" && i.DownloadID != ""
	case IntentProviderDelete:
		complete = i.GrabID != "" && i.Placement.Named() && i.LibraryPlacement == (PlacementKey{}) ||
			i.ItemID != "" && !i.Placement.Named() && i.LibraryPlacement.Named()
	case IntentDirCleanup:
		complete = i.GrabID != "" && i.DownloadDir != ""
	case IntentArrReacquire:
		complete = i.ItemID != "" && i.FileID != "" && i.Arr != ""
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

func (i Intent) DedupeKey() string {
	switch i.Kind {
	case IntentArrFail:
		return fmt.Sprintf("%s:%s:%d", i.Kind, i.GrabID, i.FailureSeq)
	case IntentProviderDelete:
		if i.Placement.Named() {
			return fmt.Sprintf("%s:%s:%d", i.Kind, i.GrabID, i.Placement.AttemptID())
		}
		key := i.LibraryPlacement
		return fmt.Sprintf("%s:%s:%q:%q:%q", i.Kind, i.ItemID, key.Provider, key.AccountID, key.ProviderTorrentID)
	case IntentDirCleanup:
		return fmt.Sprintf("%s:%s", i.Kind, i.GrabID)
	case IntentArrReacquire:
		return fmt.Sprintf("%s:%s:%s", i.Kind, i.ItemID, i.FileID)
	}
	return ""
}

func (i Intent) TargetBucket() string {
	switch i.Kind {
	case IntentArrFail, IntentArrReacquire:
		return i.Arr + ":" + cmp.Or(i.Provider, "local")
	case IntentProviderDelete:
		return i.Target().Provider + ":" + i.Target().AccountID
	case IntentDirCleanup:
		return "filesystem"
	}
	return ""
}
