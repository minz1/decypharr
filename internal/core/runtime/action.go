package runtime

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/task"
)

type DownloadRequest struct {
	ItemID    string
	Protocol  grab.Protocol
	Placement outcome.PlacementContext
	NZBMetaID string
	Link      string
	File      store.LibraryFile
}

type Downloader interface {
	Download(ctx context.Context, request DownloadRequest, into io.Writer) error
}

func (r *Runtime) act(ctx context.Context, snapshot store.GrabSnapshot, tries int) plan {
	st := snapshot.State
	design, err := r.draft(ctx, snapshot)
	defer design.free()
	if err == nil && len(design.files) == 0 {
		return r.actionFailed(ctx, st, "the release has no files to keep")
	}
	if err == nil {
		err = r.materialize(ctx, snapshot, design)
	}
	if ctx.Err() != nil {
		return r.at(st.Phase, 0)
	}
	if err == nil {
		var completed grab.State
		if completed, err = r.publish(ctx, snapshot, design); err == nil {
			return r.follow(completed)
		}
	}
	if r.movedOn(ctx, st) {
		return r.at(st.Phase, 0)
	}
	r.log.Warn().Err(err).Str("grab_id", st.ID).Int("tries", tries+1).Msg("A post-download action did not finish")
	if tries+1 < r.config.Limits.ActionAttempts {
		return r.again(st.Phase, tries+1)
	}
	return r.actionFailed(ctx, st, fmt.Sprintf("the %s action failed: %v", st.Admission.DownloadAction, err))
}

func (r *Runtime) movedOn(ctx context.Context, st grab.State) bool {
	bounded, cancel := task.Detached(ctx, r.timing.StoreTimeout)
	defer cancel()
	held, found, err := r.store.GetGrab(bounded, st.ID)
	return err == nil && (!found || held.State.Phase != grab.PhaseActing)
}

func (r *Runtime) actionFailed(ctx context.Context, st grab.State, reason string) plan {
	return r.settle(ctx, st.ID, 0, func(store.GrabSnapshot) change {
		return change{event: grab.ActionFailed{Permanent: true, Reason: reason, At: r.now()}}
	})
}

func (r *Runtime) materialize(ctx context.Context, snapshot store.GrabSnapshot, design blueprint) error {
	admission := snapshot.State.Admission
	if admission.DownloadAction == profile.ActionNone {
		return nil
	}
	out, err := r.openOutput(ctx, snapshot.State)
	if err != nil {
		return err
	}
	defer out.close()
	for _, planned := range r.layout(snapshot.State, design.files) {
		if err = ctx.Err(); err != nil {
			return err
		}
		switch {
		case planned.stream:
			err = r.writeStream(out, planned, design)
		case admission.DownloadAction == profile.ActionSymlink:
			err = out.link(planned, filepath.Join(design.mountPath, planned.file.Name))
		default:
			err = r.download(ctx, out, snapshot, design, planned)
		}
		if err != nil {
			return fmt.Errorf("file %q: %w", planned.name, err)
		}
	}
	return nil
}

func (r *Runtime) writeStream(out output, planned plannedOutput, design blueprint) error {
	return out.write(planned, func(into io.Writer) error {
		_, err := io.WriteString(into, r.config.StreamURL(design.itemID, planned.file.LibraryFile)+"\n")
		return err
	})
}

func (r *Runtime) downloader(protocol grab.Protocol) Downloader {
	if protocol == grab.ProtocolNZB {
		return r.config.UsenetDownloader
	}
	return r.config.LinkDownloader
}

type countingWriter struct {
	into    io.Writer
	written int64
	moving  func()
}

func (w *countingWriter) Write(data []byte) (int, error) {
	n, err := w.into.Write(data)
	w.written += int64(n)
	w.moving()
	return n, err
}

func (r *Runtime) download(
	ctx context.Context, out output, snapshot store.GrabSnapshot, design blueprint, planned plannedOutput,
) error {
	st, file := snapshot.State, planned.file
	fetcher := r.downloader(st.Protocol)
	if fetcher == nil {
		return fmt.Errorf("no %s downloader is configured", st.Protocol)
	}
	if out.complete(planned.name, file.SizeBytes) {
		return nil
	}
	request := DownloadRequest{
		ItemID: design.itemID, Protocol: st.Protocol, NZBMetaID: st.NZBMetaID, File: file.LibraryFile,
	}
	if st.Protocol == grab.ProtocolTorrent {
		placement, _ := snapshot.ActivePlacement()
		request.Placement = placement.Context()
		link, err := r.resolve(ctx, request.Placement, file.link)
		if err != nil {
			return err
		}
		request.Link = link
	}
	select {
	case r.fetching <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-r.fetching }()
	return out.write(planned, func(into io.Writer) error {
		bounded, cancel := context.WithCancel(ctx)
		defer cancel()
		stalled := time.AfterFunc(r.timing.DownloadStall, cancel)
		defer stalled.Stop()
		counted := &countingWriter{into: into, moving: func() { stalled.Reset(r.timing.DownloadStall) }}
		if err := fetcher.Download(bounded, request, counted); err != nil {
			return err
		}
		if file.SizeBytes > 0 && counted.written != file.SizeBytes {
			return fmt.Errorf("%d bytes arrived, not %d", counted.written, file.SizeBytes)
		}
		return nil
	})
}

func (r *Runtime) resolve(ctx context.Context, placement outcome.PlacementContext, link string) (string, error) {
	bucket := keyOf(placement).Bucket()
	client, known := r.client(bucket)
	if !known {
		return "", fmt.Errorf("no provider client for %q", bucket)
	}
	if _, paused := r.accounts.pausedUntil(bucket, r.now()); paused {
		return "", fmt.Errorf("the account %q is paused", bucket)
	}
	bounded, cancel := context.WithTimeout(ctx, r.timing.PollTimeout)
	defer cancel()
	direct, seen := client.ResolveLink(bounded, placement, link)
	if seen.Kind() == outcome.ObsReady && direct != "" {
		return direct, nil
	}
	if seen.Kind() == outcome.ObsAccountError {
		r.pauseAccount(bucket, seen)
	}
	return "", fmt.Errorf("no download link: %s: %s", seen, seen.Reason())
}
