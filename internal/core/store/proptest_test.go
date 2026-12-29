package store_test

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
	"github.com/sirrobot01/decypharr/internal/proptest"
)

const (
	propSeeds    = 250
	propShards   = 5
	propOps      = 60
	propSlots    = 2
	propVariants = 4
	provider     = "realdebrid"
	account      = "main"
)

type op struct {
	name string
	slot int
	v    int
}

func (o op) String() string { return fmt.Sprintf("%s(%d,%d)", o.name, o.slot, o.v) }

type handler struct {
	weight   int
	harmless bool
	run      func(*world, op)
}

func handlers() map[string]handler {
	poll := func(build func(outcome.PlacementContext) outcome.Observation) func(*world, op) {
		return func(w *world, o op) { w.poll(o, build, false) }
	}
	reasoned := func(build func(outcome.PlacementContext, string) outcome.Observation) func(*world, op) {
		return poll(func(p outcome.PlacementContext) outcome.Observation { return build(p, "why") })
	}
	submitted := func(build func(outcome.PlacementContext, string) outcome.Observation) func(*world, op) {
		return func(w *world, o op) {
			w.move(o, grab.SubmitObserved{
				Observation: build(outcome.PlacementContext{Provider: provider}, "why"), At: w.now,
			})
		}
	}
	event := func(build func(*world) grab.Event) func(*world, op) {
		return func(w *world, o op) { w.move(o, build(w)) }
	}
	return map[string]handler{
		"create_torrent":   {6, true, func(w *world, o op) { w.create(o, grab.ProtocolTorrent) }},
		"create_nzb":       {3, true, func(w *world, o op) { w.create(o, grab.ProtocolNZB) }},
		"submit_start":     {12, true, event(func(w *world) grab.Event { return grab.SubmitStarted{At: w.now} })},
		"submit_rejected":  {1, false, submitted(outcome.ProviderRejected)},
		"submit_throttled": {1, true, submitted(outcome.Throttled)},
		"submit_transient": {1, true, submitted(outcome.TransientError)},
		"submit_invalid": {1, true, event(func(w *world) grab.Event {
			return grab.SubmitObserved{At: w.now}
		})},
		"attach_placement": {14, false, (*world).attach},
		"attach_gone":      {2, false, (*world).attachGone},
		"poll_invalid": {1, true, poll(func(outcome.PlacementContext) outcome.Observation {
			return outcome.Observation{}
		})},
		"poll_queued": {2, true, poll(func(p outcome.PlacementContext) outcome.Observation {
			return outcome.Queued(p, 0)
		})},
		"poll_downloading": {3, true, func(w *world, o op) {
			w.poll(o, func(p outcome.PlacementContext) outcome.Observation {
				return outcome.Downloading(p, float64(o.v)/propVariants)
			}, false)
		}},
		"poll_finalizing":      {3, true, poll(outcome.FinalizingNoLinks)},
		"poll_ready":           {8, true, poll(outcome.Ready)},
		"poll_not_yet_visible": {2, true, reasoned(outcome.NotYetVisible)},
		"poll_absent":          {2, true, reasoned(outcome.ConfirmedAbsent)},
		"poll_absent_for_good": {1, false, func(w *world, o op) {
			w.poll(o, func(p outcome.PlacementContext) outcome.Observation {
				return outcome.ConfirmedAbsent(p, "why")
			}, true)
		}},
		"poll_rejected":      {2, false, reasoned(outcome.ProviderRejected)},
		"poll_throttled":     {2, true, reasoned(outcome.Throttled)},
		"poll_transient_err": {2, true, reasoned(outcome.TransientError)},
		"poll_account_err":   {2, true, reasoned(outcome.AccountError)},
		"stale_attempt_poll": {4, true, (*world).stalePoll},
		"refresh_files":      {3, true, (*world).refreshFiles},
		"stale_commit":       {3, true, (*world).staleCommit},
		"usenet_ready": {3, true, event(func(w *world) grab.Event {
			return grab.UsenetReady{NZBMetaID: "meta", At: w.now}
		})},
		"usenet_fail_missing": {1, false, event(func(w *world) grab.Event {
			return grab.UsenetFailed{Verdict: outcome.ArticlesMissing(answertest.Missing(w.t)), At: w.now}
		})},
		"usenet_fail_plain": {1, false, event(func(w *world) grab.Event { return grab.UsenetFailed{At: w.now} })},
		"action_complete":   {9, true, event(func(w *world) grab.Event { return grab.ActionCompleted{At: w.now} })},
		"action_retryable":  {1, true, event(func(w *world) grab.Event { return grab.ActionFailed{At: w.now} })},
		"action_fail": {1, false, event(func(w *world) grab.Event {
			return grab.ActionFailed{Permanent: true, At: w.now}
		})},
		"retry_request":  {3, true, event(func(w *world) grab.Event { return grab.RetryRequested{At: w.now} })},
		"deadline":       {2, false, (*world).expire},
		"delete_request": {3, false, (*world).remove},
		"publish":        {6, false, (*world).publish},
		"outbox":         {6, true, (*world).drain},
		"reopen_db":      {0, true, (*world).reopen},
	}
}

func generate(seed int64) []op {
	r := rand.New(rand.NewPCG(uint64(seed), 0))
	all := handlers()
	if seed%4 == 0 {
		crashing := all["reopen_db"]
		crashing.weight = 4
		all["reopen_db"] = crashing
	}
	var bag []string
	for _, name := range slices.Sorted(maps.Keys(all)) {
		bag = append(bag, slices.Repeat([]string{name}, all[name].weight)...)
	}
	ops := make([]op, propOps)
	for i := range ops {
		ops[i] = op{bag[r.IntN(len(bag))], r.IntN(propSlots), r.IntN(propVariants)}
	}
	return ops
}

func simplify(o op) []op {
	var out []op
	if o.v > 0 {
		out = append(out, op{o.name, o.slot, 0})
	}
	if o.slot > 0 {
		out = append(out, op{o.name, 0, o.v})
	}
	return out
}

type tracked struct {
	state   grab.State
	earlier []grab.State
	held    []grab.PlacementRef
	absent  map[grab.AttemptID]bool
	verdict outcome.VerdictKind
}

type world struct {
	t        *testing.T
	db       *store.Store
	path     string
	now      time.Time
	made     int
	slots    [propSlots]*tracked
	removed  map[string]bool
	replaced map[string]bool
	library  map[string]store.LibraryItemSnapshot
	intents  map[int64]store.OutboxIntent
	flying   []store.OutboxIntent
	gone     []grab.State
	reached  map[grab.Phase]int
	problems []string
}

func (w *world) failf(format string, args ...any) {
	w.problems = append(w.problems, fmt.Sprintf(format, args...))
}

func (w *world) open() {
	var err error
	if w.path == "" {
		w.db, err = store.OpenMemory(w.t.Context())
	} else {
		w.db, err = store.Open(w.t.Context(), w.path)
	}
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) create(o op, protocol grab.Protocol) {
	if w.slots[o.slot] != nil {
		return
	}
	w.made++
	id := fmt.Sprintf("g%d", w.made)
	admission := grab.Admission{
		ProfileName:    "sonarr",
		Category:       "tv",
		DownloadAction: profile.ActionSymlink,
		DownloadDir:    "/downloads/tv/" + id,
	}
	if o.v == 0 {
		admission.Manual = true
	} else {
		admission.OwningArr = "sonarr"
	}
	key := fmt.Sprintf("%s%d", protocol, o.slot)
	if o.v > 1 {
		key = string(protocol) + "-shared"
	}
	st, err := grab.New(grab.NewParams{
		ID: id, LookupKey: key, Protocol: protocol, ReleaseName: "Release",
		Admission: admission, At: w.now,
	})
	if err != nil {
		w.failf("admit: %v", err)
		return
	}
	if _, err = w.db.CreateGrab(w.t.Context(), st, ""); err != nil {
		w.failf("create: %v", err)
		return
	}
	w.checkReplaced(st)
	w.slots[o.slot] = &tracked{state: st, absent: map[grab.AttemptID]bool{}}
}

func (w *world) checkReplaced(st grab.State) {
	fails, err := w.db.ListIntents(w.t.Context(), store.OutboxFilter{
		Kinds:  []grab.IntentKind{grab.IntentArrFail},
		States: []store.IntentState{store.IntentPending, store.IntentRunning},
	})
	if err != nil {
		w.failf("list failures: %v", err)
	}
	for _, fail := range fails {
		if fail.Intent.Arr == st.Admission.OwningArr && fail.Intent.DownloadID == st.LookupKey {
			w.failf("%+v would fail the replacement %s", fail, st.ID)
		}
	}
}

func (w *world) move(o op, ev grab.Event) {
	g := w.slots[o.slot]
	if g == nil {
		return
	}
	next, intents, err := grab.Transition(g.state, ev)
	if err != nil {
		if _, refused := errors.AsType[*grab.RefusedEventError](err); !refused || next != g.state || intents != nil {
			w.failf("%v: refused with %v but answered %+v, %+v", o, err, next, intents)
		}
		return
	}
	done, err := w.db.CommitTransition(w.t.Context(),
		store.CommitTransitionParams{From: g.state, Next: next, Intents: intents})
	if err != nil {
		w.failf("%v: commit: %v", o, err)
		return
	}
	w.advance(g, done.Grab.State, ev)
}

func (w *world) advance(g *tracked, next grab.State, ev grab.Event) {
	if next.FailureSeq > g.state.FailureSeq {
		g.verdict = permitted(ev)
	}
	if _, retried := ev.(grab.RetryRequested); retried {
		g.verdict = outcome.VerdictNone
	}
	if next != g.state {
		g.earlier = append(g.earlier, g.state)
	}
	g.state = next
	w.reached[next.Phase]++
}

func permitted(ev grab.Event) outcome.VerdictKind {
	var obs outcome.Observation
	switch e := ev.(type) {
	case grab.UsenetFailed:
		return e.Verdict.Kind()
	case grab.SubmitObserved:
		obs = e.Observation
	case grab.ProviderObserved:
		obs = e.Observation
	}
	if obs.Kind() == outcome.ObsProviderRejected {
		return outcome.VerdictProviderRejected
	}
	return outcome.VerdictNone
}

func (w *world) attach(o op) {
	g := w.slots[o.slot]
	if g == nil {
		return
	}
	params := w.attachment(g.state, fmt.Sprintf("T%d", o.v))
	done, err := w.db.AttachPlacement(w.t.Context(), params)
	if w.refused(o, torrentKey(params.ProviderTorrentID), err) {
		return
	}
	if err != nil {
		if _, refused := errors.AsType[*grab.RefusedEventError](err); !refused || g.state.Protocol != grab.ProtocolNZB {
			w.failf("%v: attach: %v", o, err)
		}
		return
	}
	g.held = append(g.held, done.Placement)
	w.advance(g, done.Grab.State, grab.PlacementAttached{})
}

func torrentKey(torrentID string) grab.PlacementKey {
	return grab.PlacementKey{Provider: provider, AccountID: account, ProviderTorrentID: torrentID}
}

func (w *world) attachment(from grab.State, torrentID string) store.AttachPlacementParams {
	return store.AttachPlacementParams{
		From: from, Provider: provider, AccountID: account, ProviderTorrentID: torrentID,
		ProviderPhase: grab.ProviderQueued, AddedAt: w.now, At: w.now,
	}
}

func (w *world) refused(o op, key grab.PlacementKey, err error) bool {
	deleting := false
	for _, intent := range w.intents {
		held := intent.State == store.IntentRunning || intent.State == store.IntentPending && intent.Attempts > 0
		if intent.Intent.Kind == grab.IntentProviderDelete && held &&
			intent.Intent.Target() == key {
			deleting = true
		}
	}
	_, conflict := errors.AsType[*store.ConflictError](err)
	if conflict != deleting {
		w.failf("%v: claiming %+v while a delete is running (%v) = %v", o, key, deleting, err)
	}
	return conflict
}

func (w *world) attachGone(o op) {
	if len(w.gone) == 0 {
		return
	}
	from := w.gone[o.v%len(w.gone)]
	key := torrentKey(fmt.Sprintf("T%d", o.v))
	_, err := w.db.AttachPlacement(w.t.Context(), w.attachment(from, key.ProviderTorrentID))
	if _, missing := errors.AsType[*store.NotFoundError](err); !missing {
		w.failf("%v: attach to a removed grab = %v, want it not found", o, err)
	}
	owed := grab.DeleteOrphanPlacement(from.ID, key, "").DedupeKey()
	intents, err := w.db.ListIntents(w.t.Context(), store.OutboxFilter{GrabID: from.ID})
	if err != nil || !slices.ContainsFunc(intents, func(i store.OutboxIntent) bool {
		return i.Intent.DedupeKey() == owed
	}) {
		w.failf("%v: %+v is forgotten at the provider, %v", o, key, err)
	}
}

func named(ref grab.PlacementRef) outcome.PlacementContext {
	return outcome.PlacementContext{
		Provider: ref.Provider(), AccountID: ref.AccountID(), ProviderTorrentID: ref.ProviderTorrentID(),
	}
}

func (w *world) poll(o op, build func(outcome.PlacementContext) outcome.Observation, exhausted bool) {
	g := w.slots[o.slot]
	if g == nil {
		return
	}
	active := g.state.Active
	obs := build(named(active))
	w.move(o, grab.ProviderObserved{Placement: active, Observation: obs, RecoveryExhausted: exhausted, At: w.now})
	if obs.Kind() == outcome.ObsConfirmedAbsent && !g.state.Active.Named() {
		g.absent[active.AttemptID()] = true
	}
}

func (w *world) refreshFiles(o op) {
	g := w.slots[o.slot]
	if g == nil {
		return
	}
	for _, ref := range g.held {
		params := store.CommitTransitionParams{
			From: g.state, Next: g.state, At: w.now,
			PlacementFiles: &store.PlacementFilesUpdate{Placement: ref, FilesJSON: fmt.Sprintf(`["%d"]`, o.v)},
		}
		held := ref == g.state.Active
		for _, wins := range []bool{held, false} {
			done, err := w.db.CommitTransition(w.t.Context(), params)
			if _, conflict := errors.AsType[*store.ConflictError](err); conflict == wins || (err == nil) != wins {
				w.failf("%v: files of %+v on %+v = %v, want them stored: %v", o, ref, g.state.Active, err, wins)
			}
			if wins && err == nil {
				w.advance(g, done.Grab.State, grab.SubmitStarted{})
			}
		}
	}
}

func (w *world) stalePoll(o op) {
	g := w.slots[o.slot]
	if g == nil {
		return
	}
	for _, ref := range append([]grab.PlacementRef{{}}, g.held...) {
		if ref == g.state.Active && ref.Named() {
			continue
		}
		for _, obs := range []outcome.Observation{
			outcome.ProviderRejected(named(ref), "why"), outcome.Ready(named(ref)),
			outcome.ConfirmedAbsent(named(ref), "why"), outcome.Throttled(named(ref), "why"),
		} {
			next, intents, err := grab.Transition(g.state,
				grab.ProviderObserved{Placement: ref, Observation: obs, RecoveryExhausted: true, At: w.now})
			if next != g.state || intents != nil || err != nil {
				w.failf("a stale %v on %+v = %+v, %+v, %v", obs, ref, next, intents, err)
			}
		}
	}
}

func (w *world) staleCommit(o op) {
	g := w.slots[o.slot]
	if g == nil || len(g.earlier) == 0 {
		return
	}
	from := g.earlier[o.v%len(g.earlier)]
	next, intents, err := grab.Transition(from, grab.DeleteRequested{At: w.now})
	if err != nil {
		w.failf("delete of an earlier state: %v", err)
		return
	}
	_, err = w.db.CommitTransition(w.t.Context(),
		store.CommitTransitionParams{From: from, Next: next, Intents: intents})
	if _, conflict := errors.AsType[*store.ConflictError](err); !conflict {
		w.failf("a commit from an earlier state = %v, want a conflict", err)
	}
}

func (w *world) expire(o op) {
	g := w.slots[o.slot]
	if g == nil {
		return
	}
	deadline, ok := grab.NextDeadline(g.state, grab.Deadlines{
		Submitting: time.Second, Preparing: time.Second, Throttled: time.Second, ThrottledMax: time.Second,
		Stalled: time.Second, AwaitingLinks: time.Second,
	}, time.Time{})
	if !ok {
		return
	}
	if deadline.Due.After(w.now) {
		w.now = deadline.Due
	}
	before := g.state.Phase
	w.move(o, grab.DeadlineExpired{Deadline: deadline, At: w.now})
	if g.state.Phase == before {
		w.failf("%v expired in %v and nothing happened", deadline.Kind, before)
	}
}

func (w *world) remove(o op) {
	g := w.slots[o.slot]
	if g == nil {
		return
	}
	if g.state.Phase != grab.PhaseDeleting {
		w.move(o, grab.DeleteRequested{At: w.now})
		return
	}
	if deleted, err := w.db.DeleteGrab(w.t.Context(), g.state.ID); err != nil || !deleted {
		w.failf("delete grab = %v, %v", deleted, err)
	}
	w.removed[g.state.ID] = true
	w.gone = append(w.gone, g.state)
	w.slots[o.slot] = nil
}

func (w *world) publish(o op) {
	g := w.slots[o.slot]
	if g == nil || (g.state.Phase != grab.PhaseActing && g.state.Phase != grab.PhaseComplete) {
		return
	}
	before, known := w.library[g.state.LookupKey]
	params := store.PublishLibraryItemParams{
		ID:        g.state.LookupKey,
		Protocol:  g.state.Protocol,
		Name:      g.state.ReleaseName,
		Category:  g.state.Admission.Category,
		MountPath: "/mnt/" + g.state.LookupKey,
		NZBMetaID: g.state.NZBMetaID,
		Files: []store.LibraryFile{
			{ID: "file-" + g.state.LookupKey, Name: "a.mkv", RelPath: "a.mkv", SizeBytes: 1},
		},
		PublishedAt: w.now, ExpectedUpdatedAt: before.UpdatedAt,
	}
	if params.PublishedAt.Before(before.UpdatedAt) {
		params.PublishedAt = before.UpdatedAt
	}
	if g.state.Active.Named() {
		params.Active = g.state.Active.Key()
		params.Placements = []store.LibraryPlacement{{Key: params.Active, DownloadedAt: g.state.DownloadedAt}}
	}
	if known {
		w.stalePublish(o, params)
	}
	item, err := w.db.PublishLibraryItem(w.t.Context(), params)
	if params.Active.Named() && w.refused(o, params.Active, err) {
		return
	}
	if err != nil {
		w.failf("publish: %v", err)
		return
	}
	w.library[params.ID] = item
	w.checkDisplaced(o, before.Active, item)
}

func (w *world) stalePublish(o op, params store.PublishLibraryItemParams) {
	late, moved := params, params
	late.PublishedAt = params.ExpectedUpdatedAt.Add(-time.Nanosecond)
	moved.ExpectedUpdatedAt = params.ExpectedUpdatedAt.Add(-time.Nanosecond)
	for _, stale := range []store.PublishLibraryItemParams{late, moved} {
		_, err := w.db.PublishLibraryItem(w.t.Context(), stale)
		if _, conflict := errors.AsType[*store.ConflictError](err); !conflict {
			w.failf("%v: a stale publish = %v, want a conflict", o, err)
		}
	}
}

func (w *world) checkDisplaced(o op, before grab.PlacementKey, item store.LibraryItemSnapshot) {
	intents, err := w.db.ListIntents(w.t.Context(), store.OutboxFilter{ItemID: item.ID})
	if err != nil {
		w.failf("list intents of %s: %v", item.ID, err)
	}
	owed := 0
	for _, intent := range intents {
		if _, known := w.intents[intent.ID]; known {
			continue
		}
		owed++
		if intent.Intent.Target() != before || intent.State != store.IntentPending {
			w.failf("%v: displacing %+v owes %+v", o, before, intent)
		}
	}
	if displaced := before.Named() && before != item.Active; displaced != (owed == 1) || owed > 1 {
		w.failf("%v: replacing %+v by %+v owes %d deletes", o, before, item.Active, owed)
	}
}

func (w *world) drain(o op) {
	leased, err := w.db.LeaseDueIntents(w.t.Context(), w.now, 2)
	if err != nil {
		w.failf("lease: %v", err)
		return
	}
	for i, intent := range leased {
		if intent.State != store.IntentRunning || intent.NextAttemptAt.After(w.now) || intent.Attempts < 1 {
			w.failf("leased %+v at %v", intent, w.now)
		}
		if i > 0 && (intent.CreatedAt.Before(leased[i-1].CreatedAt) ||
			intent.CreatedAt.Equal(leased[i-1].CreatedAt) && intent.ID < leased[i-1].ID) {
			w.failf("leased %d after %d", intent.ID, leased[i-1].ID)
		}
		w.intents[intent.ID] = intent
		if intent.Intent.Kind == grab.IntentProviderDelete {
			w.contend(o, intent.Intent.Target())
		}
	}
	w.flying = append(w.flying, leased...)
	if o.v == propVariants-1 {
		return
	}
	for _, intent := range w.flying {
		w.deliver(o, intent)
	}
	w.flying = nil
}

func (w *world) contend(o op, key grab.PlacementKey) {
	for _, g := range w.slots {
		if g != nil {
			_, err := w.db.AttachPlacement(w.t.Context(), w.attachment(g.state, key.ProviderTorrentID))
			w.refused(o, key, err)
		}
	}
	_, err := w.db.PublishLibraryItem(w.t.Context(), store.PublishLibraryItemParams{
		ID: "contended", Protocol: grab.ProtocolTorrent, Name: "Release", Category: "tv", MountPath: "/mnt/contended",
		Active: key, Placements: []store.LibraryPlacement{{Key: key}}, PublishedAt: w.now,
	})
	w.refused(o, key, err)
}

func (w *world) deliver(o op, intent store.OutboxIntent) {
	ctx := w.t.Context()
	target := intent.Intent.Target()
	held, _, err := w.db.GetIntent(ctx, intent.ID)
	references, countErr := w.db.PlacementReferenceCount(ctx,
		target.Provider, target.AccountID, target.ProviderTorrentID)
	if err = errors.Join(err, countErr); err != nil {
		w.failf("deliver %+v: %v", intent, err)
		return
	}
	var moved bool
	switch {
	case intent.Intent.Kind == grab.IntentProviderDelete && references > 0:
		_, moved, err = w.db.CancelIntent(ctx, intent.ID, "still in use", w.now)
	case o.v == 0:
		_, moved, err = w.db.AckIntent(ctx, intent.ID, w.now)
	case o.v == 1:
		_, moved, err = w.db.RetryIntent(ctx, intent.ID, w.now.Add(time.Second), "down", w.now)
	default:
		_, moved, err = w.db.DeadLetterIntent(ctx, intent.ID, "gave up", w.now)
	}
	if err != nil || moved != (held.State == store.IntentRunning) {
		w.failf("deliver %+v = %v, %v; it was %s", intent, moved, err, held.State)
	}
	if held.State != store.IntentRunning && intent.Intent.Kind != grab.IntentArrFail {
		w.failf("%+v became %s while it was delivered", intent, held.State)
	}
}

func (w *world) reopen(op) {
	w.flying = nil
	if err := w.db.Close(); err != nil {
		w.failf("close: %v", err)
	}
	w.open()
	if _, err := w.db.RecoverRunningIntents(w.t.Context(), w.now); err != nil {
		w.failf("recover: %v", err)
	}
	running, err := w.db.ListIntents(w.t.Context(),
		store.OutboxFilter{States: []store.IntentState{store.IntentRunning}})
	if err != nil || len(running) > 0 {
		w.failf("still running after a restart: %+v, %v", running, err)
	}
}

func (w *world) check(o op, harmless bool) {
	ctx := w.t.Context()
	grabs, grabErr := w.db.ListGrabs(ctx, store.GrabFilter{})
	intents, intentErr := w.db.ListIntents(ctx, store.OutboxFilter{})
	items, itemErr := w.db.ListLibraryItems(ctx)
	if err := errors.Join(grabErr, intentErr, itemErr); err != nil {
		w.failf("read back: %v", err)
		return
	}
	w.checkOutbox(o, harmless, intents)
	keys := map[string]store.OutboxIntent{}
	for _, intent := range intents {
		keys[intent.Intent.DedupeKey()] = intent
	}
	stored := map[string]store.GrabSnapshot{}
	for _, held := range grabs {
		stored[held.State.ID] = held
	}
	for _, g := range w.slots {
		if g != nil {
			w.checkGrab(g, stored[g.state.ID], keys)
			delete(stored, g.state.ID)
		}
	}
	if len(stored) > 0 {
		w.failf("the store holds unknown grabs %+v", stored)
	}
	for id := range w.removed {
		if _, cleaned := keys["dir_cleanup:"+id]; !cleaned {
			w.failf("grab %s went without its directory cleanup", id)
		}
	}
	w.checkReferences(grabs, items)
}

func (w *world) checkOutbox(o op, harmless bool, intents []store.OutboxIntent) {
	if harmless && len(intents) != len(w.intents) {
		w.failf("%v owes something: %d intents became %d", o, len(w.intents), len(intents))
	}
	now := make(map[int64]store.OutboxIntent, len(intents))
	for _, intent := range intents {
		now[intent.ID] = intent
		before, known := w.intents[intent.ID]
		if known && before.Intent != intent.Intent {
			w.failf("intent %d changed from %+v to %+v", intent.ID, before.Intent, intent.Intent)
		}
		if known && len(store.IntentSuccessors(before.State)) == 0 && before != intent {
			w.failf("a finished intent changed from %+v to %+v", before, intent)
		}
	}
	for id, before := range w.intents {
		if _, kept := now[id]; !kept {
			w.failf("intent %+v disappeared", before)
		}
	}
	w.intents = now
}

func (w *world) checkGrab(g *tracked, held store.GrabSnapshot, keys map[string]store.OutboxIntent) {
	st := g.state
	if held.State != st {
		w.failf("stored %+v, want %+v", held.State, st)
	}
	if st.FailureVerdict.Kind() != g.verdict {
		w.failf("grab %s carries the verdict %v, want %v", st.ID, st.FailureVerdict, g.verdict)
	}
	w.checkFailures(st, keys)
	w.checkPlacements(g, held, keys)
	cleanup, cleaned := keys["dir_cleanup:"+st.ID]
	if cleaned != (st.Phase == grab.PhaseDeleting) {
		w.failf("grab %s in %v owes a directory cleanup: %v", st.ID, st.Phase, cleaned)
	}
	if cleaned && !strings.HasSuffix(cleanup.Intent.DownloadDir, "/tv/"+st.ID) {
		w.failf("grab %s cleans up %q", st.ID, cleanup.Intent.DownloadDir)
	}
}

func (w *world) checkFailures(st grab.State, keys map[string]store.OutboxIntent) {
	for seq := 1; seq <= st.FailureSeq+1; seq++ {
		intent, owed := keys[fmt.Sprintf("arr_fail:%s:%d", st.ID, seq)]
		if want := st.Admission.OwningArr != "" && seq <= st.FailureSeq; owed != want {
			w.failf("grab %s failure %d of %d is owed: %v, want %v", st.ID, seq, st.FailureSeq, owed, want)
		}
		if owed {
			w.checkFailure(st, intent)
		}
	}
}

func (w *world) checkFailure(st grab.State, intent store.OutboxIntent) {
	key, seq := intent.Intent.DedupeKey(), intent.Intent.FailureSeq
	current := st.Phase == grab.PhaseFailed && seq == st.FailureSeq
	wanted := current && w.wantedElsewhere(st)
	if wanted {
		w.replaced[key] = true
	}
	if !current && len(store.IntentSuccessors(intent.State)) > 0 {
		w.failf("grab %s in %v would still tell the arr about failure %d", st.ID, st.Phase, seq)
	}
	if current && intent.State == store.IntentCancelled && !w.replaced[key] {
		w.failf("grab %s never tells the arr about failure %d", st.ID, seq)
	}
	if current && intent.Intent.Verdict != st.FailureVerdict {
		w.failf("grab %s tells the arr %v, not %v", st.ID, intent.Intent.Verdict, st.FailureVerdict)
	}
	still, err := w.db.ArrFailStillCurrent(w.t.Context(), intent.ID)
	if err != nil || still != (current && !wanted && intent.State == store.IntentRunning) {
		w.failf("failure %d of grab %s, wanted elsewhere %v and %s, is current: %v, %v",
			seq, st.ID, wanted, intent.State, still, err)
	}
}

func (w *world) wantedElsewhere(st grab.State) bool {
	return slices.ContainsFunc(w.slots[:], func(g *tracked) bool {
		return g != nil && g.state.ID != st.ID && g.state.LookupKey == st.LookupKey &&
			g.state.Admission.OwningArr == st.Admission.OwningArr &&
			g.state.Phase != grab.PhaseFailed && g.state.Phase != grab.PhaseDeleting
	})
}

func (w *world) checkPlacements(g *tracked, held store.GrabSnapshot, keys map[string]store.OutboxIntent) {
	for i, placement := range held.Placements {
		attempt := placement.Ref.AttemptID()
		active := g.state.Active == placement.Ref
		if placement.Status.Live() != active {
			w.failf("placement %+v is %s, active %v", placement.Ref, placement.Status, active)
		}
		_, deleted := keys[fmt.Sprintf("provider_delete:%s:%d", g.state.ID, attempt)]
		shared := slices.ContainsFunc(held.Placements, func(other store.PlacementSnapshot) bool {
			return other.Ref != placement.Ref && other.Ref.Key() == placement.Ref.Key()
		})
		if active && deleted {
			w.failf("the held placement %+v is to be deleted", placement.Ref)
		}
		if !active && !deleted && !g.absent[attempt] && !shared {
			w.failf("placement %d %+v is forgotten at the provider", i, placement.Ref)
		}
		if g.absent[attempt] && deleted {
			w.failf("an absent placement %+v is to be deleted", placement.Ref)
		}
	}
	if len(held.Placements) != len(g.held) {
		w.failf("grab %s has %d placements, want %d", g.state.ID, len(held.Placements), len(g.held))
	}
}

func (w *world) checkReferences(grabs []store.GrabSnapshot, items []store.LibraryItemSnapshot) {
	want := map[grab.PlacementKey]int{}
	for v := range propVariants {
		want[torrentKey(fmt.Sprintf("T%d", v))] = 0
	}
	for _, held := range grabs {
		if held.State.Active.Named() {
			want[held.State.Active.Key()]++
		}
	}
	for _, item := range items {
		for _, placement := range item.Placements {
			want[placement.Key]++
		}
		if !reflect.DeepEqual(item, w.library[item.ID]) {
			w.failf("the library holds %+v, want %+v", item, w.library[item.ID])
		}
	}
	if len(items) != len(w.library) {
		w.failf("the library holds %d items, want %d", len(items), len(w.library))
	}
	for key, count := range want {
		got, err := w.db.PlacementReferenceCount(w.t.Context(), key.Provider, key.AccountID, key.ProviderTorrentID)
		if err != nil || got != count {
			w.failf("%+v has %d references, %v; want %d", key, got, err, count)
		}
	}
}

func replay(t *testing.T, ops []op, reached map[grab.Phase]int) []string {
	t.Helper()
	w := &world{
		t:        t,
		now:      time.Unix(1_800_000_000, 0),
		removed:  map[string]bool{},
		replaced: map[string]bool{},
		library:  map[string]store.LibraryItemSnapshot{},
		intents:  map[int64]store.OutboxIntent{},
		reached:  reached,
	}
	if slices.ContainsFunc(ops, func(o op) bool { return o.name == "reopen_db" }) {
		w.path = filepath.Join(t.TempDir(), "decypharr.db")
	}
	w.open()
	defer func() { _ = w.db.Close() }()
	all := handlers()
	for i, o := range ops {
		w.now = w.now.Add(time.Duration(o.v%2) * time.Second)
		all[o.name].run(w, o)
		w.check(o, all[o.name].harmless)
		if len(w.problems) > 0 {
			return append([]string{fmt.Sprintf("after step %d, %v:", i+1, o)}, w.problems...)
		}
	}
	return nil
}

func TestGrabsKeepTheirInvariantsThroughAnySequence(t *testing.T) {
	t.Parallel()
	for shard := range int64(propShards) {
		t.Run(fmt.Sprintf("shard %d", shard), func(t *testing.T) {
			t.Parallel()
			reached := make(map[grab.Phase]int)
			proptest.CheckWhy(t, proptest.Config{Seeds: propSeeds / propShards}, func(seed int64) []op {
				return generate(seed*propShards - shard)
			}, func(ops []op) []string { return replay(t, ops, reached) }, simplify)
			t.Logf("steps ended in %v", reached)
			for _, phase := range grab.Phases() {
				if reached[phase] == 0 {
					t.Errorf("no step ended in %v", phase)
				}
			}
		})
	}
}
