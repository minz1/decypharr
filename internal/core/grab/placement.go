package grab

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
)

type AttemptID int64

type PlacementKey struct {
	Provider          string `json:"provider,omitempty"`
	AccountID         string `json:"account_id,omitempty"`
	ProviderTorrentID string `json:"provider_torrent_id,omitempty"`
}

func (k PlacementKey) Bucket() string { return k.Provider + ":" + k.AccountID }

func (k PlacementKey) Named() bool {
	return outcome.PlacementContext{
		Provider: k.Provider, AccountID: k.AccountID, ProviderTorrentID: k.ProviderTorrentID,
	}.Named()
}

type PlacementRef struct {
	provider          string
	accountID         string
	providerTorrentID string
	attemptID         AttemptID
}

func NewPlacementRef(provider, accountID, providerTorrentID string, attemptID AttemptID) (PlacementRef, error) {
	placement := outcome.PlacementContext{
		Provider: provider, AccountID: accountID, ProviderTorrentID: providerTorrentID,
	}
	if !placement.Named() || attemptID <= 0 {
		return PlacementRef{}, fmt.Errorf("placement %q/%q/%q attempt %d is unnamed",
			provider, accountID, providerTorrentID, attemptID)
	}
	return PlacementRef{
		provider: provider, accountID: accountID, providerTorrentID: providerTorrentID, attemptID: attemptID,
	}, nil
}

type placementWire struct {
	Provider          string    `json:"provider,omitempty"`
	AccountID         string    `json:"account_id,omitempty"`
	ProviderTorrentID string    `json:"provider_torrent_id,omitempty"`
	AttemptID         AttemptID `json:"attempt_id,omitempty"`
}

func (r PlacementRef) MarshalJSON() ([]byte, error) {
	return json.Marshal(placementWire{
		Provider: r.provider, AccountID: r.accountID, ProviderTorrentID: r.providerTorrentID, AttemptID: r.attemptID,
	})
}

func (r *PlacementRef) UnmarshalJSON(data []byte) error {
	var wire placementWire
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return fmt.Errorf("decode a placement: %w", err)
	}
	if wire == (placementWire{}) {
		*r = PlacementRef{}
		return nil
	}
	ref, err := NewPlacementRef(wire.Provider, wire.AccountID, wire.ProviderTorrentID, wire.AttemptID)
	if err != nil {
		return err
	}
	*r = ref
	return nil
}

func (r PlacementRef) Provider() string { return r.provider }

func (r PlacementRef) AccountID() string { return r.accountID }

func (r PlacementRef) ProviderTorrentID() string { return r.providerTorrentID }

func (r PlacementRef) AttemptID() AttemptID { return r.attemptID }

func (r PlacementRef) Named() bool { return r != (PlacementRef{}) }

func (r PlacementRef) Key() PlacementKey {
	return PlacementKey{Provider: r.provider, AccountID: r.accountID, ProviderTorrentID: r.providerTorrentID}
}
