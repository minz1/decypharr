package migrate

import (
	"cmp"
	"maps"
	"slices"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

const usenetProvider = "usenet"

type readiness int

const (
	unusable readiness = iota
	partial
	ready
)

type candidate struct {
	key       string
	placement *legacyPlacement
	readiness readiness
	uncovered int
	live      int
}

func liveNames(e *legacyEntry) []string {
	var names []string
	for _, key := range slices.Sorted(maps.Keys(e.files)) {
		file := e.files[key]
		name := cmp.Or(file.name, key)
		if name != "" && file.size >= 0 && !file.deletion {
			names = append(names, name)
		}
	}
	return names
}

func (d *draft) liveFiles() []string {
	var names []string
	for _, file := range d.item.Params.Files {
		if !file.Deleted {
			names = append(names, file.Name)
		}
	}
	return names
}

func assess(key string, placement *legacyPlacement, live []string) candidate {
	out := candidate{key: key, placement: placement, live: len(live)}
	for _, name := range live {
		if held := placement.files[name]; held == nil || held.link == "" {
			out.uncovered++
		}
	}
	downloaded := placement.status == statusDownloaded || (placement.status == "" && placement.hasDownloadedAt)
	switch {
	case placement.status == statusFailed || (out.live > 0 && out.uncovered == out.live):
		out.readiness = unusable
	case downloaded && out.uncovered == 0:
		out.readiness = ready
	default:
		out.readiness = partial
	}
	return out
}

func preference(a, b candidate) int {
	return cmp.Or(
		cmp.Compare(b.readiness, a.readiness),
		cmp.Compare(b.placement.downloadedAt, a.placement.downloadedAt),
		cmp.Compare(a.key, b.key),
	)
}

func (d *draft) placements() (string, error) {
	held := d.held()
	if len(held) == 0 {
		return SkipNoPlacement, nil
	}
	all := slices.SortedFunc(maps.Values(held), preference)
	if all[0].readiness == unusable {
		return SkipNoUsable, nil
	}
	active := d.activate(all)
	for _, name := range slices.Sorted(maps.Keys(held)) {
		kept := held[name]
		if kept.placement.status == statusFailed {
			d.warnf("dropped the errored placement at %q", name)
			continue
		}
		placement, err := libraryPlacement(d.found.entry, name, kept.placement)
		if err != nil {
			return "", err
		}
		if name == active {
			d.item.Params.Active = placement.Key
		} else if kept.readiness != ready {
			d.warnf("the backup placement at %q is not ready (status %q, %d of %d live files without a link)",
				name, kept.placement.status, kept.uncovered, kept.live)
		}
		d.item.Params.Placements = append(d.item.Params.Placements, placement)
	}
	return "", nil
}

func (d *draft) held() map[string]candidate {
	e := d.found.entry
	live := d.liveFiles()
	held := map[string]candidate{}
	for _, key := range slices.Sorted(maps.Keys(e.providers)) {
		placement := e.providers[key]
		switch {
		case placement.provider == "" || !named(placement.id):
			d.warnf("dropped an unnamed placement %q (provider %q, torrent id %q)",
				key, placement.provider, placement.id)
		case placement.provider == usenetProvider:
			d.warnf("dropped a usenet placement from a torrent")
		case placement.hasRemovedAt:
			d.warnf("dropped the placement at %q, which was removed from the provider", key)
		default:
			next := assess(key, placement, live)
			kept, taken := held[placement.provider]
			if taken {
				d.warnf("two placements at %q; only one is kept", placement.provider)
			}
			if !taken || replaces(next, kept, e.activeProvider) {
				held[placement.provider] = next
			}
		}
	}
	return held
}

func replaces(next, kept candidate, active string) bool {
	switch {
	case next.readiness != kept.readiness:
		return next.readiness > kept.readiness
	case next.key == active:
		return true
	case kept.key == active:
		return false
	}
	return preference(next, kept) < 0
}

func (d *draft) activate(all []candidate) string {
	wanted := d.found.entry.activeProvider
	best := all[:1]
	for len(best) < len(all) && all[len(best)].readiness == all[0].readiness {
		best = all[:len(best)+1]
	}
	chosen := best[0]
	for _, matches := range []func(candidate) bool{
		func(c candidate) bool { return c.key == wanted },
		func(c candidate) bool { return c.placement.provider == wanted },
	} {
		if at := slices.IndexFunc(best, matches); at >= 0 {
			chosen = best[at]
			break
		}
	}
	name := chosen.placement.provider
	switch {
	case wanted == "":
		d.warnf("no active placement recorded; using %q", name)
	case wanted != chosen.key && wanted != name:
		d.warnf("the recorded active placement %q is missing or less ready; using %q", wanted, name)
	}
	if chosen.readiness != ready {
		d.warnf("the active placement at %q is not ready (status %q, %d of %d live files without a link)",
			name, chosen.placement.status, chosen.uncovered, chosen.live)
	}
	return name
}

func libraryPlacement(e *legacyEntry, name string, held *legacyPlacement) (store.LibraryPlacement, error) {
	files := make([]provider.File, 0, len(held.files))
	for _, fileName := range slices.Sorted(maps.Keys(held.files)) {
		legacy := held.files[fileName]
		file := provider.File{ID: legacy.id, Name: fileName, Path: cmp.Or(legacy.path, fileName), Link: legacy.link}
		if known := e.files[fileName]; known != nil {
			file.Size = known.size
		}
		files = append(files, file)
	}
	encoded, err := provider.EncodeFiles(files)
	if err != nil {
		return store.LibraryPlacement{}, err
	}
	placement := store.LibraryPlacement{
		Key:       grab.PlacementKey{Provider: name, ProviderTorrentID: held.id},
		FilesJSON: encoded,
	}
	if held.hasDownloadedAt && held.downloadedAt > 0 {
		placement.DownloadedAt = time.Unix(held.downloadedAt, 0).UTC()
	}
	return placement, nil
}
