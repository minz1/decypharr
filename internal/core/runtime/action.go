package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/fsutil"
	"github.com/sirrobot01/decypharr/pkg/strm"
)

const partialSuffix = ".partial"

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
	defer r.releaseMount(st.LookupKey)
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
		err = r.publish(ctx, snapshot, design)
	}
	if err == nil {
		return r.settle(ctx, st.ID, 0, func(store.GrabSnapshot) change {
			return change{event: grab.ActionCompleted{At: r.now()}}
		})
	}
	r.log.Warn().Err(err).Str("grab_id", st.ID).Int("tries", tries+1).Msg("A post-download action did not finish")
	if tries+1 < r.config.Limits.ActionAttempts {
		return r.again(st.Phase, tries+1)
	}
	return r.actionFailed(ctx, st, fmt.Sprintf("the %s action failed: %v", st.Admission.DownloadAction, err))
}

func (r *Runtime) actionFailed(ctx context.Context, st grab.State, reason string) plan {
	return r.settle(ctx, st.ID, 0, func(store.GrabSnapshot) change {
		return change{event: grab.ActionFailed{Permanent: true, Reason: reason, At: r.now()}}
	})
}

type output struct {
	root     *os.Root
	dirMode  fs.FileMode
	fileMode fs.FileMode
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
	defer func() { _ = out.root.Close() }()
	streams := map[string]bool{}
	for _, file := range design.files {
		if err = ctx.Err(); err != nil {
			return err
		}
		switch admission.DownloadAction {
		case profile.ActionSymlink:
			err = out.link(file.RelPath, filepath.Join(design.mountPath, file.Name))
		case profile.ActionSTRM:
			err = r.writeStream(ctx, out, snapshot, design, file, streams)
		case profile.ActionDownload:
			err = r.download(ctx, out, snapshot, design, file)
		case profile.ActionNone:
		}
		if err != nil {
			return fmt.Errorf("file %q: %w", file.RelPath, err)
		}
	}
	return nil
}

func (r *Runtime) openOutput(ctx context.Context, st grab.State) (output, error) {
	dir := st.Admission.DownloadDir
	if err := fsutil.MkdirShared(dir, r.config.DirMode); err != nil {
		return output{}, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return output{}, err
	}
	held, found, err := r.store.GetGrab(ctx, st.ID)
	if err == nil && found && held.State.Phase == grab.PhaseActing {
		return output{root: root, dirMode: r.config.DirMode, fileMode: r.config.FileMode}, nil
	}
	closeErr := root.Close()
	if err == nil {
		err = errors.New("the grab is no longer acting")
		_ = os.Remove(dir)
	}
	return output{}, errors.Join(err, closeErr)
}

func (o output) prepare(name string) error {
	if dir := path.Dir(name); dir != "." {
		return o.root.MkdirAll(dir, o.dirMode.Perm())
	}
	return nil
}

func (o output) link(name, target string) error {
	if err := o.prepare(name); err != nil {
		return err
	}
	if current, err := o.root.Readlink(name); err == nil && current == target {
		return nil
	}
	partial := name + partialSuffix
	if err := o.clear(partial); err != nil {
		return err
	}
	if err := o.root.Symlink(target, partial); err != nil {
		return err
	}
	return o.root.Rename(partial, name)
}

func (o output) clear(name string) error {
	if err := o.root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (o output) write(name string, fill func(io.Writer) error) error {
	if err := o.prepare(name); err != nil {
		return err
	}
	partial := name + partialSuffix
	if err := o.clear(partial); err != nil {
		return err
	}
	file, err := o.root.OpenFile(partial, os.O_CREATE|os.O_EXCL|os.O_WRONLY, o.fileMode.Perm())
	if err != nil {
		return err
	}
	if err = errors.Join(fill(file), file.Sync(), file.Close()); err != nil {
		return errors.Join(err, o.clear(partial))
	}
	return o.root.Rename(partial, name)
}

func (o output) complete(name string, size int64) bool {
	info, err := o.root.Lstat(name)
	return err == nil && info.Mode().IsRegular() && size > 0 && info.Size() == size
}

func (r *Runtime) writeStream(
	ctx context.Context, out output, snapshot store.GrabSnapshot, design blueprint, file plannedFile,
	taken map[string]bool,
) error {
	if strm.IsSidecar(file.Name) && r.downloader(snapshot.State.Protocol) != nil {
		return r.download(ctx, out, snapshot, design, file)
	}
	name := strm.FileName(file.RelPath, false)
	if taken[name] {
		name = strm.FileName(file.RelPath, true)
	}
	taken[name] = true
	return out.write(name, func(into io.Writer) error {
		_, err := io.WriteString(into, r.config.StreamURL(design.itemID, file.LibraryFile)+"\n")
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
	ctx context.Context, out output, snapshot store.GrabSnapshot, design blueprint, file plannedFile,
) error {
	st := snapshot.State
	fetcher := r.downloader(st.Protocol)
	if fetcher == nil {
		return fmt.Errorf("no %s downloader is configured", st.Protocol)
	}
	if out.complete(file.RelPath, file.SizeBytes) {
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
	return out.write(file.RelPath, func(into io.Writer) error {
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
