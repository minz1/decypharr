package migrate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

type Item struct {
	Params    store.PublishLibraryItemParams
	Bad       bool
	UpdatedAt time.Time
}

const (
	rankProven = iota
	rankUnproven
	rankBlocked
	rankUnprovenBlocked
	rankIneligible
)

type draft struct {
	found    record
	id       string
	item     Item
	folder   string
	skip     string
	unproven bool
	unserved error
	warnings []string
	blockers []string
}

func (d *draft) warnf(format string, args ...any) {
	d.warnings = append(d.warnings, fmt.Sprintf(format, args...))
}

func (d *draft) blockf(format string, args ...any) {
	d.blockers = append(d.blockers, fmt.Sprintf(format, args...))
}

func (d *draft) rank() int {
	blocked := len(d.blockers) > 0
	switch {
	case d.skip != "":
		return rankIneligible
	case !d.unproven && !blocked:
		return rankProven
	case d.unproven && !blocked:
		return rankUnproven
	case !d.unproven && blocked:
		return rankBlocked
	default:
		return rankUnprovenBlocked
	}
}

type planner struct {
	opts      Options
	report    Report
	queue     map[string][]*legacyEntry
	manifests manifests
	served    manifests
}

func plan(ctx context.Context, opts Options) ([]Item, Report, error) {
	source, err := readSource(ctx, opts.FromDir)
	if err != nil {
		return nil, Report{}, err
	}
	p := &planner{
		opts: opts, queue: map[string][]*legacyEntry{}, manifests: manifests{dir: manifestDir(opts)},
		served: manifests{dir: cmp.Or(opts.ServedNZBMetaDir, manifestDir(opts))},
	}
	for _, grabbed := range source.queue {
		if grabbed.fault == nil {
			key := strings.ToLower(grabbed.key)
			p.queue[key] = append(p.queue[key], grabbed.entry)
		}
	}
	items, err := p.library(source.library)
	p.queueOnly(source)
	return items, p.report, errors.Join(err, p.manifests.close(), p.served.close(), ctx.Err())
}

func (p *planner) library(records []record) ([]Item, error) {
	winners, err := p.winners(records)
	if err != nil {
		return nil, err
	}
	accepted := p.accept(winners)
	p.claimFileIDs(accepted)
	if err = p.claimMountPaths(accepted); err != nil {
		return nil, err
	}
	p.assignAccounts(accepted)
	p.reportUnserved(accepted)
	items := make([]Item, 0, len(accepted))
	for _, d := range accepted {
		items = append(items, d.item)
		p.report.MigratedItems++
		p.report.MigratedFiles += len(d.item.Params.Files)
		p.report.MigratedPlacements += len(d.item.Params.Placements)
	}
	return items, nil
}

func itemID(found record) string {
	if found.fault != nil {
		return strings.ToLower(found.key)
	}
	return strings.ToLower(cmp.Or(found.entry.infoHash, found.key))
}

func (p *planner) winners(records []record) ([]*draft, error) {
	p.report.Scanned += len(records)
	groups := map[string][]*draft{}
	slices.SortFunc(records, func(a, b record) int { return cmp.Compare(a.key, b.key) })
	for _, found := range records {
		id := itemID(found)
		if found.fault != nil {
			p.report.skip(id, found.folder, SkipUndecodable)
			p.report.warnf(id, "record %q cannot be decoded: %v", found.key, found.fault)
			continue
		}
		d, err := p.draft(id, found)
		if err != nil {
			return nil, err
		}
		groups[id] = append(groups[id], d)
	}
	winners := make([]*draft, 0, len(groups))
	for _, group := range groups {
		slices.SortStableFunc(group, func(a, b *draft) int {
			return cmp.Or(
				cmp.Compare(a.rank(), b.rank()),
				cmp.Compare(b.found.entry.updatedAt, a.found.entry.updatedAt),
			)
		})
		winners = append(winners, group[0])
	}
	slices.SortFunc(winners, func(a, b *draft) int {
		return cmp.Or(cmp.Compare(a.found.entry.createdAt, b.found.entry.createdAt), cmp.Compare(a.id, b.id))
	})
	for _, winner := range winners {
		for _, loser := range groups[winner.id][1:] {
			p.report.skip(loser.id, loser.found.entry.name, SkipDuplicate)
			if winner.skip == "" {
				p.conflicts(winner, loser)
			}
		}
	}
	return winners, nil
}

func (p *planner) accept(winners []*draft) []*draft {
	var accepted []*draft
	for _, d := range winners {
		for _, warning := range d.warnings {
			p.report.warnf(d.id, "%s", warning)
		}
		if d.skip != "" {
			p.report.skip(d.id, d.found.entry.name, d.skip)
			continue
		}
		if d.unproven && !p.acceptUnproven(d) {
			continue
		}
		for _, blocker := range d.blockers {
			p.report.blockf(d.id, "%s", blocker)
		}
		accepted = append(accepted, d)
	}
	return accepted
}

func (p *planner) acceptUnproven(d *draft) bool {
	switch p.opts.Unproven {
	case UnprovenSkip:
		p.report.skip(d.id, d.found.entry.name, SkipNoEvidence)
		return false
	case UnprovenMigrate:
		p.report.warnf(d.id, "migrated although nothing records that its post-download action finished")
	case UnprovenRefuse:
		p.report.blockf(d.id,
			"nothing records that the post-download action of %q finished; choose to migrate or skip such items",
			d.found.entry.name)
	}
	return true
}

func (p *planner) draft(id string, found record) (*draft, error) {
	d := &draft{found: found, id: id}
	e := found.entry
	protocol, known := d.protocol()
	if !known {
		d.skip = SkipProtocol
		return d, nil
	}
	judged := judge(e, p.queue[strings.ToLower(found.key)])
	if judged.skip != "" {
		d.skip = judged.skip
		return d, nil
	}
	d.unproven = judged.unproven
	d.item = Item{Params: store.PublishLibraryItemParams{ID: id, Protocol: protocol}, Bad: e.bad}
	if err := p.fill(d); err != nil || d.skip != "" {
		return d, err
	}
	if original := cmp.Or(e.infoHash, found.key); original != id {
		d.warnf("id lowercased from %q; existing STRM URLs carry the original spelling", original)
	}
	if slices.ContainsFunc(p.queue[strings.ToLower(found.key)], func(g *legacyEntry) bool { return !proven(g) }) {
		d.warnf("migrated, but a grab of this item was unfinished")
	}
	d.item.Params.Name = d.required("name", e.name, id)
	d.item.Params.Category = d.required("category", e.category, p.opts.defaultCategory())
	d.times()
	return d, nil
}

func (p *planner) fill(d *draft) error {
	params := &d.item.Params
	if d.skip = d.files(); d.skip != "" {
		return nil
	}
	if params.Protocol == grab.ProtocolNZB {
		params.NZBMetaID = d.manifestID()
		if params.NZBMetaID == "" {
			d.skip = SkipNoManifest
			return nil
		}
		p.checkManifest(d)
	} else {
		reason, err := d.placements()
		if err != nil || reason != "" {
			d.skip = reason
			return err
		}
	}
	d.mount(config.WebDavFolderNaming(p.opts.FolderNaming))
	return nil
}

func (p *planner) checkManifest(d *draft) {
	params := &d.item.Params
	if err := p.manifests.check(params.NZBMetaID, params.Files); err != nil {
		d.blockf("NZB manifest of %q: %v", d.found.entry.name, err)
		return
	}
	if p.served.dir != p.manifests.dir {
		d.unserved = p.served.check(params.NZBMetaID, params.Files)
	}
}

func (d *draft) protocol() (grab.Protocol, bool) {
	e := d.found.entry
	switch protocol := grab.Protocol(e.protocol); protocol {
	case grab.ProtocolTorrent, grab.ProtocolNZB:
		return protocol, true
	}
	if e.protocol != "" {
		return "", false
	}
	inferred := grab.ProtocolTorrent
	if _, usenet := e.providers[usenetProvider]; usenet {
		inferred = grab.ProtocolNZB
	}
	d.warnf("no protocol recorded; treated as %s", inferred)
	return inferred, true
}

func (d *draft) required(what, value, fallback string) string {
	if value != "" {
		return value
	}
	d.warnf("no %s recorded; using %q", what, fallback)
	return fallback
}

func named(id string) bool { return id != "" && id != "0" }

func (d *draft) manifestID() string {
	e := d.found.entry
	for _, key := range []string{e.activeProvider, usenetProvider} {
		if placement := e.providers[key]; placement != nil && named(placement.id) {
			return placement.id
		}
	}
	if !named(e.infoHash) {
		return ""
	}
	d.warnf("no usenet placement; the NZB metadata id is taken from the entry")
	return e.infoHash
}

func (d *draft) times() {
	e := d.found.entry
	seconds := cmp.Or(e.createdAt, e.addedOn, e.updatedAt)
	if e.createdAt <= 0 {
		seconds = max(seconds, 1)
		d.warnf("no created time recorded; using %s", time.Unix(seconds, 0).UTC().Format(time.RFC3339))
	}
	created := time.Unix(seconds, 0).UTC()
	updated := created
	if e.updatedAt > seconds {
		updated = time.Unix(e.updatedAt, 0).UTC()
	}
	if e.updatedAt > 0 && e.updatedAt < seconds {
		d.warnf("updated before it was created; the updated time is set to the created time")
	}
	if e.bad && updated.Equal(created) {
		updated = created.Add(time.Nanosecond)
	}
	d.item.Params.PublishedAt, d.item.UpdatedAt = created, updated
}

func (p *planner) conflicts(winner, loser *draft) {
	kept := map[string]string{}
	for _, file := range winner.item.Params.Files {
		kept[file.Name] = file.ID
	}
	for _, name := range liveNames(loser.found.entry) {
		id := ""
		for key, file := range loser.found.entry.files {
			if cmp.Or(file.name, key) == name {
				id = file.id
			}
		}
		if id != "" && kept[name] != id {
			p.report.warnf(winner.id,
				"file %q of the duplicate record %q has the id %s, which is not preserved (kept %q)",
				name, loser.found.key, id, kept[name])
		}
	}
	for _, placement := range loser.found.entry.providers {
		if named(placement.id) && placement.provider != usenetProvider && !slices.ContainsFunc(
			winner.item.Params.Placements, func(held store.LibraryPlacement) bool {
				return held.Key.Provider == placement.provider && held.Key.ProviderTorrentID == placement.id
			}) {
			p.report.warnf(winner.id, "placement %q at %q of the duplicate record %q is not preserved",
				placement.id, placement.provider, loser.found.key)
		}
	}
}

type fileOwner struct {
	item string
	name string
}

func (p *planner) claimFileIDs(drafts []*draft) {
	owners := map[string]fileOwner{}
	for _, d := range drafts {
		for _, file := range d.item.Params.Files {
			if file.Deleted {
				continue
			}
			if other, taken := owners[file.ID]; taken {
				p.report.blockf(d.id, "live file %q and live file %q of item %s share the file id %s",
					file.Name, other.name, other.item, file.ID)
				continue
			}
			owners[file.ID] = fileOwner{d.id, file.Name}
		}
	}
	for _, d := range drafts {
		for i := range d.item.Params.Files {
			if file := &d.item.Params.Files[i]; file.Deleted {
				p.claimDeleted(owners, d.id, file)
			}
		}
	}
}

func (p *planner) claimDeleted(owners map[string]fileOwner, item string, file *store.LibraryFile) {
	id := file.ID
	for attempt := 1; ; attempt++ {
		if _, taken := owners[id]; !taken {
			break
		}
		id = derivedFileID(item, file.Name, strconv.Itoa(attempt))
	}
	if id != file.ID {
		p.report.warnf(item, "deleted file %q shared the id %s with another file; it gets %s",
			file.Name, file.ID, id)
		file.ID = id
	}
	owners[id] = fileOwner{item, file.Name}
}

func (p *planner) claimMountPaths(drafts []*draft) error {
	held := map[string]*draft{}
	for _, d := range drafts {
		path := d.found.entry.mountPath
		if path == "" {
			if p.opts.MountRoot == "" {
				return errors.New("the legacy library stores no mount paths; give the mount root (mount.mount_path)")
			}
			path = filepath.Join(p.opts.MountRoot, allFolder, d.folder)
		}
		d.item.Params.MountPath = path
		folder := store.MountFolder(path, d.id)
		if other, taken := held[folder]; taken {
			p.report.blockf(d.id, "it would be mounted as %q (%s), which is also the folder of item %s (%s)",
				folder, path, other.id, other.item.Params.MountPath)
			continue
		}
		held[folder] = d
	}
	return nil
}

func (p *planner) reportUnserved(drafts []*draft) {
	for _, d := range drafts {
		switch {
		case d.unserved == nil:
		case p.opts.Verify:
			p.report.blockf(d.id, "the server would not find its NZB manifest in %s: %v", p.served.dir, d.unserved)
		default:
			p.report.warnf(d.id, "copy its NZB manifest to %s before the server starts: %v", p.served.dir, d.unserved)
		}
	}
}

func (p *planner) assignAccounts(drafts []*draft) {
	missing := map[string][]string{}
	for _, d := range drafts {
		params := &d.item.Params
		for i := range params.Placements {
			key := &params.Placements[i].Key
			key.AccountID = p.opts.accountID(key.Provider)
			if key.AccountID == "" {
				missing[key.Provider] = append(missing[key.Provider], d.id)
			}
			if key.Provider == params.Active.Provider {
				params.Active.AccountID = key.AccountID
			}
		}
	}
	for _, alias := range slices.Sorted(maps.Keys(missing)) {
		p.report.blockf(alias, "no account id is mapped for this provider, used by %d items (first: %s)",
			len(missing[alias]), missing[alias][0])
	}
}

func (p *planner) queueOnly(source legacySource) {
	held := map[string]bool{}
	for _, found := range source.library {
		held[strings.ToLower(found.key)] = true
		held[itemID(found)] = true
	}
	slices.SortFunc(source.queue, func(a, b record) int { return cmp.Compare(a.key, b.key) })
	for _, grabbed := range source.queue {
		id := strings.ToLower(grabbed.key)
		if held[id] {
			continue
		}
		p.report.Scanned++
		p.report.skip(id, grabbed.entry.name, grabReason(grabbed))
	}
}
