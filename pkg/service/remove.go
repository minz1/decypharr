package service

import (
	"context"
	"errors"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
)

var ErrNoGrab = errors.New("no such grab")

func (s *Service) DeleteGrab(ctx context.Context, grabID string, withItem bool, reason string) error {
	held, found, err := s.Store.GetGrab(ctx, grabID)
	if err != nil {
		return err
	}
	if !found {
		return ErrNoGrab
	}
	if err = s.Runtime.Commander().Delete(ctx, grabID, api.DeleteOptions{DeleteFiles: true}); err != nil {
		return err
	}
	if !withItem {
		return nil
	}
	err = s.Runtime.RemoveLibraryItem(ctx, held.State.LookupKey, reason)
	if errors.Is(err, runtime.ErrNoLibraryItem) {
		return nil
	}
	return err
}

func (s *Service) DeleteItem(ctx context.Context, itemID, reason string) error {
	if _, found := s.Library.Entry(itemID); !found {
		return ErrNoItem
	}
	held, err := s.Store.FindGrabsByLookupKey(ctx, itemID)
	if err != nil {
		return err
	}
	for _, snapshot := range held {
		if snapshot.State.Phase == grab.PhaseDeleting {
			continue
		}
		options := api.DeleteOptions{DeleteFiles: true}
		if err = s.Runtime.Commander().Delete(ctx, snapshot.State.ID, options); err != nil {
			return err
		}
	}
	return s.Runtime.RemoveLibraryItem(ctx, itemID, reason)
}
