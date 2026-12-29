package service

import (
	"context"
	"errors"

	"github.com/sirrobot01/decypharr/internal/core/api"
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
	if !withItem {
		return s.Runtime.Commander().Delete(ctx, grabID, api.DeleteOptions{DeleteFiles: true})
	}
	err = s.Runtime.RemoveGrabWithItem(ctx, grabID, held.State.LookupKey, reason)
	if errors.Is(err, runtime.ErrNoLibraryItem) {
		return nil
	}
	return err
}

func (s *Service) DeleteItem(ctx context.Context, itemID, reason string) error {
	if _, found := s.Library.Entry(itemID); !found {
		return ErrNoItem
	}
	return s.Runtime.RemoveItemWithGrabs(ctx, itemID, reason)
}
