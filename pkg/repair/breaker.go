package repair

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/flight"
)

// Class is the kind of failure a heal answers. With the provider it names a breaker bucket, so an outage of one
// provider's hosters is judged apart from missing usenet articles or a provider that dropped a torrent.
type Class string

const (
	// ClassHosterLink is a hoster that is down or a download link that cannot be generated.
	ClassHosterLink Class = "hoster_link"
	// ClassUsenetSegment is a usenet article the servers no longer have.
	ClassUsenetSegment Class = "usenet_segment"
	// ClassUsenetManifest is an NZB whose manifest or content is missing, invalid or corrupt.
	ClassUsenetManifest Class = "usenet_manifest"
	// ClassDropped is a torrent its provider no longer lists.
	ClassDropped Class = "dropped"
	// ClassOther is every other failure that leads to an Arr file being deleted.
	ClassOther Class = "other"
)

// usenetProvider is the provider name of every NZB entry.
const usenetProvider = "usenet"

// unknownProvider names the provider of an entry that cannot be read.
const unknownProvider = "unknown"

// ClassForReason returns the class of a probe failure reason.
func ClassForReason(reason string) Class {
	switch reason {
	case reasonHosterUnavailable, reasonEmptyDownloadLink:
		return ClassHosterLink
	case reasonUsenetSegmentMissing:
		return ClassUsenetSegment
	case reasonUsenetCorruptContent, "usenet_manifest_missing", "usenet_manifest_invalid":
		return ClassUsenetManifest
	case "torrent_not_found", "placement_not_found":
		// The provider no longer has the torrent: the same event the manager files under dropped.
		return ClassDropped
	default:
		return ClassOther
	}
}

// Bucket is the unit the breaker judges: one provider and one class of failure.
type Bucket struct {
	Provider string
	Class    Class
}

func (b Bucket) String() string { return b.Provider + "/" + string(b.Class) }

// breakerState is the state of one bucket.
//
//	closed    heals pass, within the caps
//	tripped   heals are held; entered when a run or the rolling window finds too many confirmed failures
//	releasing a later run found the bucket under threshold with a passing canary; its held entries are
//	          re-probed and drained through the caps, over as many runs as the caps need, then the bucket closes
type breakerState string

const (
	breakerClosed    breakerState = "closed"
	breakerTripped   breakerState = "tripped"
	breakerReleasing breakerState = "releasing"
)

// successors lists every state a bucket may move to from s; it is the whole transition table.
func (s breakerState) successors() []breakerState {
	switch s {
	case breakerClosed:
		return []breakerState{breakerTripped}
	case breakerTripped:
		// tripped -> tripped is a fresh over-threshold observation: it restarts the release clock.
		return []breakerState{breakerTripped, breakerReleasing}
	case breakerReleasing:
		return []breakerState{breakerTripped, breakerClosed}
	}
	return nil
}

var errBreakerEdge = errors.New("illegal breaker transition")

// bucketBreaker is the state of one bucket and the evidence it was judged on.
type bucketBreaker struct {
	state breakerState
	// since is when the bucket entered its state; a refreshed trip counts as entering again.
	since time.Time
	// trippedRun is the sweep that last tripped the bucket, "" when no sweep did; only a later run releases it.
	trippedRun string
	reason     holdReason
	// confirmed holds each subject confirmed broken, for the rolling window.
	confirmed map[string]*confirmation
	// refused counts the illegal moves of every bucket; nil counts nothing.
	refused *atomic.Uint64
}

// transition is the only way a bucket changes state.
func (b *bucketBreaker) transition(to breakerState, at time.Time, runID string, reason holdReason) error {
	if !slices.Contains(b.state.successors(), to) {
		if b.refused != nil {
			b.refused.Add(1)
		}
		return fmt.Errorf("%w: %s -> %s", errBreakerEdge, b.state, to)
	}
	b.state, b.since = to, at
	if to == breakerTripped {
		b.trippedRun, b.reason = runID, reason
	} else {
		b.reason = holdNone // the hold ended; a releasing bucket's own holds set it again
	}
	return nil
}

type holdReason string

const (
	holdNone               holdReason = ""
	holdTripped            holdReason = "tripped"
	holdCanaryFailed       holdReason = "canary_failed"
	holdCanaryInconclusive holdReason = "canary_inconclusive"
	// holdNoCanary holds a tripped bucket, or the drain of a releasing one, that has nothing recently good to probe:
	// only a later sweep that samples the provider, or an operator force, releases it.
	holdNoCanary holdReason = "no_canary"
	// holdDraining holds an entry of a releasing bucket that the caps left for the next run of the drain.
	holdDraining holdReason = "draining"
)

// hint says what a bucket held for this reason is waiting for.
func (r holdReason) hint() string {
	if r == holdNoCanary {
		return "waiting for a sweep or force"
	}
	return ""
}

type canaryOutcome int

const (
	// canaryNone is no signal: no recently good entry exists to probe.
	canaryNone canaryOutcome = iota
	canaryPass
	canaryFail
	// canaryInconclusive is a canary that neither passed nor showed this bucket's failure.
	canaryInconclusive
	// canaryAborted is a probe cut off because the service stopped. It says nothing about the provider, so it holds
	// the evaluation that asked but is never cached and never trips a bucket.
	canaryAborted
)

type canaryVerdict struct {
	outcome canaryOutcome
	at      time.Time
}

// canaryFunc probes recently good entries of the bucket's provider.
type canaryFunc func(ctx context.Context, bucket Bucket, settings config.BreakerSettings) canaryOutcome

type healRecord struct {
	at     time.Time
	bucket Bucket
	units  int
}

type healItem struct {
	bucket Bucket
	units  int
}

// runUsage counts what one run (a sweep, or a batch of operator work) has already admitted.
type runUsage struct {
	total     int
	perBucket map[Bucket]int
}

func newRunUsage() *runUsage { return &runUsage{perBucket: make(map[Bucket]int)} }

// bucketInput is the evidence a bucket is judged on.
type bucketInput struct {
	// runID is the sweep judging the bucket, "" outside a sweep.
	runID string
	// confirmed is the distinct confirmed subjects: this run's, or the rolling window's when probed < 0.
	confirmed int
	// probed is the entries probed on the bucket's provider this run, negative when no probe set the scale.
	probed int
	// held is how many of confirmed the breaker already held before this run.
	held int
	// inFlight is how many of probed have a reacquisition still open: no evidence either way.
	inFlight int
	// sample is what the sweep found among the provider's entries that were not already held.
	sample sweepSample
}

// sweepSample is the entries a sweep probed on a provider that were not held by the breaker, and how many were
// broken. A large enough clean sample is evidence the provider works, standing in for a canary that had nothing
// recently good to probe.
type sweepSample struct {
	probed, broken int
}

const (
	sampleMinimum       = 3
	sampleBrokenPercent = 10
)

// passes reports a sample of at least sampleMinimum entries with fewer than sampleBrokenPercent percent broken.
func (s sweepSample) passes() bool {
	return s.probed >= sampleMinimum && s.broken*100 < s.probed*sampleBrokenPercent
}

type bucketOutcome struct {
	hold holdReason
	// newlyTripped reports a transition into tripped (not a refresh), for the notification.
	newlyTripped bool
	// released reports that this evaluation moved the bucket to releasing.
	released bool
	// draining reports a releasing bucket: entries the caps leave stay held for the next run.
	draining bool
	window   []string
}

// breaker holds the bucket machines, the rolling heal ledger and the canary verdicts. It is in memory: a
// restart reseeds the ledger and the window from the reacquire journal, and held entries stay on their rows.
// A restart mid-drain therefore starts a releasing bucket closed; its held rows count there and the next sweep
// re-trips it, so the drain resumes only after another ReleaseAfter and a clean sample or canary (SM12-28, accepted:
// it holds longer, never heals more).
type breaker struct {
	mu       sync.Mutex
	settings func() config.BreakerSettings
	now      func() time.Time
	canary   canaryFunc
	buckets  map[Bucket]*bucketBreaker
	ledger   []healRecord
	verdicts map[Bucket]canaryVerdict
	flight   flight.Group[canaryOutcome]
	// lifetime is the context a canary probe is tied to; nil leaves it to the caller's detached context.
	lifetime func() context.Context
	// track leases the probe from the service's group and returns the function that ends it. A refused lease means
	// the group is stopping; nil leases nothing.
	track func() (leave func(), err error)
	// refused counts the illegal moves the buckets' transition refused.
	refused atomic.Uint64
}

// canaryProbeTimeout bounds one canary probe.
const canaryProbeTimeout = 2 * time.Minute

func newBreaker(settings func() config.BreakerSettings, canary canaryFunc) *breaker {
	return &breaker{
		settings: settings,
		now:      time.Now,
		canary:   canary,
		buckets:  make(map[Bucket]*bucketBreaker),
		verdicts: make(map[Bucket]canaryVerdict),
	}
}

func (b *breaker) bucketLocked(key Bucket) *bucketBreaker {
	bk := b.buckets[key]
	if bk == nil {
		bk = &bucketBreaker{state: breakerClosed, confirmed: make(map[string]*confirmation), refused: &b.refused}
		b.buckets[key] = bk
	}
	return bk
}

// over reports whether confirmed failures trip a bucket. With a probed scale it is the sweep rule: enough
// confirmed AND (a large share of the probed OR a large absolute count). Without one only the count applies.
func over(s config.BreakerSettings, confirmed, probed int) bool {
	if confirmed < s.MinConfirmed {
		return false
	}
	if probed < 0 {
		return true
	}
	return confirmed >= s.Confirmed || confirmed*100 >= probed*s.Percent
}

type sighting struct {
	source string
	runID  string
}

const (
	sourceAdmit = "admit"
	sourceSweep = "sweep"
	sourceRun   = "run"
	sourceSeed  = "seed"
)

// confirmation is when a subject was first confirmed broken, by whom, and whether a heal for it is being held.
type confirmation struct {
	at   time.Time
	held bool
	from sighting
}

func (c *confirmation) inWindow(cutoff time.Time) bool { return !c.at.Before(cutoff) }

// noteConfirmed records that subject was confirmed broken in key's bucket, for the rolling window. Only the first
// sighting counts: a caller retrying a held heal is the same failure, not a new one, so retries cannot keep a
// bucket tripped.
func (b *breaker) noteConfirmed(key Bucket, subject string, from sighting) {
	b.mu.Lock()
	defer b.mu.Unlock()
	confirmed := b.bucketLocked(key).confirmed
	now := b.now()
	seen := confirmed[subject]
	switch {
	case seen == nil:
		confirmed[subject] = &confirmation{at: now, from: from}
	case !seen.held && !seen.inWindow(now.Add(-b.settings().Window)):
		// Its sighting aged out of the window and it failed again: a new failure, not a retry.
		seen.at, seen.from = now, from
	}
}

func windowLinesLocked(bk *bucketBreaker, cutoff time.Time) []string {
	type seen struct {
		subject string
		c       confirmation
	}
	var in []seen
	for subject, c := range bk.confirmed {
		if c.inWindow(cutoff) {
			in = append(in, seen{subject: subject, c: *c})
		}
	}
	slices.SortFunc(in, func(x, y seen) int {
		if n := x.c.at.Compare(y.c.at); n != 0 {
			return n
		}
		return strings.Compare(x.subject, y.subject)
	})
	lines := make([]string, len(in))
	for i, s := range in {
		lines[i] = fmt.Sprintf("%s source=%s run_id=%s subject=%s",
			s.c.at.UTC().Format(time.RFC3339), s.c.from.source, s.c.from.runID, s.subject)
	}
	return lines
}

// markHeld records whether the heal for subject is being held, which keeps its sighting past the window so a
// retry is still recognised.
func (b *breaker) markHeld(key Bucket, subject string, held bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if c := b.bucketLocked(key).confirmed[subject]; c != nil {
		c.held = held
	}
}

// windowCount is the number of distinct subjects confirmed in key's bucket within the rolling window.
func (b *breaker) windowCount(key Bucket) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.windowCountLocked(key, b.now().Add(-b.settings().Window))
}

func (b *breaker) windowCountLocked(key Bucket, cutoff time.Time) int {
	bk := b.bucketLocked(key)
	counted := 0
	for subject, c := range bk.confirmed {
		switch {
		case c.inWindow(cutoff):
			counted++
		case !c.held:
			delete(bk.confirmed, subject)
		}
	}
	return counted
}

// evaluate judges key's bucket on in, moving it between states, and says whether its heals may go ahead.
// A canary, when the state calls for one and no fresh verdict is cached, runs outside the lock.
func (b *breaker) evaluate(ctx context.Context, key Bucket, in bucketInput) bucketOutcome {
	b.mu.Lock()
	out, needCanary := b.stepLocked(key, in, nil)
	b.mu.Unlock()
	if !needCanary {
		return out
	}
	verdict := b.probeCanary(ctx, key)
	b.mu.Lock()
	defer b.mu.Unlock()
	out, _ = b.stepLocked(key, in, &verdict)
	return out
}

// probeCanary runs the canary of key's bucket and caches its verdict. Concurrent callers for one bucket share a
// single probe, and the verdict is cached before any of them returns.
func (b *breaker) probeCanary(ctx context.Context, key Bucket) canaryOutcome {
	verdict, _, err := b.flight.Do(ctx, key.String(), func(ctx context.Context) (canaryOutcome, error) {
		// A caller that reached the flight after another's probe finished finds its verdict cached.
		b.mu.Lock()
		cached, ok := b.verdicts[key]
		fresh := ok && b.now().Sub(cached.at) < b.settings().CanaryCache
		b.mu.Unlock()
		if fresh {
			return cached.outcome, nil
		}
		verdict, aborted := b.runCanary(ctx, key)
		if aborted {
			return canaryAborted, nil
		}
		b.mu.Lock()
		b.verdicts[key] = canaryVerdict{outcome: verdict, at: b.now()}
		b.mu.Unlock()
		return verdict, nil
	})
	if err != nil {
		return canaryInconclusive
	}
	return verdict
}

// runCanary runs the canary once and reports whether the service stopped under it, in which case the verdict says
// nothing about the provider.
func (b *breaker) runCanary(ctx context.Context, key Bucket) (canaryOutcome, bool) {
	if b.canary == nil {
		return canaryInconclusive, false
	}
	// The flight runs without its first caller's cancellation, so the probe is bounded here instead: by a
	// timeout, and by the service's lifetime, which Stop ends; the group waits for the probe to leave.
	if b.track != nil {
		leave, err := b.track()
		if err != nil {
			return canaryAborted, true
		}
		defer leave()
	}
	if b.lifetime != nil {
		ctx = b.lifetime()
	}
	probeCtx, cancel := context.WithTimeout(ctx, canaryProbeTimeout)
	verdict := b.canary(probeCtx, key, b.settings())
	cancel()
	// A service stopped under the probe (a restart for a settings change, or shutdown) must not hold the bucket for
	// the cache's length. A timeout is different: the provider did not answer in time, and that is cached.
	return verdict, errors.Is(ctx.Err(), context.Canceled)
}

// stepLocked applies one evaluation. With needCanary true it changed nothing and wants a verdict.
func (b *breaker) stepLocked(key Bucket, in bucketInput, fresh *canaryOutcome) (bucketOutcome, bool) {
	s := b.settings()
	now := b.now()
	cutoff := now.Add(-s.Window)
	bk := b.bucketLocked(key)
	confirmed, probed := in.confirmed, in.probed
	if probed >= 0 {
		// Entries being reacquired are no evidence either way, so they leave every scale (SM12-37).
		probed -= in.inFlight
	}
	switch {
	case probed < 0:
		confirmed = b.windowCountLocked(key, cutoff)
	case bk.state == breakerReleasing:
		// The held rows are the drain's backlog, not new evidence, sample or not: a sweep after the release seldom
		// finds healthy entries due again, so only entries broken outside the hold can re-trip the bucket.
		confirmed, probed = confirmed-in.held, probed-in.held
	case bk.state != breakerClosed && bk.trippedRun != "" && in.sample.passes():
		// The provider works for the entries a sweep found that were not held, so the held ones still broken are the
		// failure that opened the bucket, not new evidence: judge the bucket on the sample alone. Without a clean
		// sample, on a closed bucket (fresh after a restart), and on one only the rolling window tripped (no sweep
		// judged its held rows yet, SM12-45), held rows count and keep or trip the hold.
		confirmed, probed = confirmed-in.held, in.sample.probed
	}
	exceeded := over(s, confirmed, probed)

	switch bk.state {
	case breakerClosed:
		if exceeded {
			return b.tripLocked(bk, now, cutoff, in.runID, holdTripped), false
		}
		return b.canaryStepLocked(bk, key, in, s, now, cutoff, fresh, false)
	case breakerTripped:
		if exceeded && in.probed < 0 {
			// The rolling window is its own clock: its old sightings age out, so a caller retrying within it must
			// not push the release further away.
			return bucketOutcome{hold: holdOf(bk)}, false
		}
		if exceeded {
			return b.tripLocked(bk, now, cutoff, in.runID, holdTripped), false
		}
		if now.Sub(bk.since) < s.ReleaseAfter || (in.runID != "" && in.runID == bk.trippedRun) {
			return bucketOutcome{hold: holdOf(bk)}, false
		}
		return b.canaryStepLocked(bk, key, in, s, now, cutoff, fresh, true)
	case breakerReleasing:
		if exceeded {
			return b.tripLocked(bk, now, cutoff, in.runID, holdTripped), false
		}
		// A drain lives over several sweeps and heals outside them, so the canary gates every evaluation of a releasing
		// bucket as it gates one on a closed bucket: a release is no free pass (SM12-31, SM12-36). An inconclusive
		// canary holds the drain (draining false), so the bucket stays releasing and its rows stay held.
		out, needCanary := b.canaryStepLocked(bk, key, in, s, now, cutoff, fresh, false)
		out.draining = !needCanary && out.hold == holdNone
		return out, needCanary
	}
	return bucketOutcome{hold: holdTripped}, false
}

func (b *breaker) tripLocked(bk *bucketBreaker, now, cutoff time.Time, runID string, reason holdReason) bucketOutcome {
	was := bk.state
	if err := bk.transition(breakerTripped, now, runID, reason); err != nil {
		return bucketOutcome{hold: holdTripped}
	}
	if was == breakerTripped {
		return bucketOutcome{hold: reason}
	}
	return bucketOutcome{hold: reason, newlyTripped: true, window: windowLinesLocked(bk, cutoff)}
}

// canaryStepLocked decides on a bucket not over threshold from its canary: a pass (or no signal) admits and, for
// a tripped bucket, releases it; a failure trips it; an inconclusive canary holds this evaluation only.
func (b *breaker) canaryStepLocked(
	bk *bucketBreaker, key Bucket, in bucketInput, s config.BreakerSettings, now, cutoff time.Time,
	fresh *canaryOutcome, releasing bool,
) (bucketOutcome, bool) {
	outcome, ok := canaryInconclusive, false
	switch cached, cachedOK := b.verdicts[key]; {
	case fresh != nil:
		outcome, ok = *fresh, true
	case cachedOK && now.Sub(cached.at) < s.CanaryCache:
		outcome, ok = cached.outcome, true
	}
	if !ok {
		return bucketOutcome{}, true
	}
	switch outcome {
	case canaryFail:
		return b.tripLocked(bk, now, cutoff, in.runID, holdCanaryFailed), false
	case canaryInconclusive, canaryAborted:
		if bk.state == breakerReleasing {
			bk.reason = holdCanaryInconclusive // the status shows the canary holding the drain, not an old reason
		}
		return bucketOutcome{hold: holdCanaryInconclusive}, false
	case canaryNone, canaryPass:
		return b.admitStepLocked(bk, in, now, cutoff, outcome == canaryNone, releasing), false
	}
	return bucketOutcome{hold: holdCanaryInconclusive}, false
}

// admitStepLocked decides on a bucket whose canary passed or had nothing to probe (noCanary): it admits, releases a
// tripped bucket (releasing) or drains a releasing one, unless without a canary the sample gives no evidence.
func (b *breaker) admitStepLocked(
	bk *bucketBreaker, in bucketInput, now, cutoff time.Time, noCanary, releasing bool,
) bucketOutcome {
	if releasing && noCanary && (in.runID == "" || !in.sample.passes()) {
		// Nothing to probe is no evidence of recovery: the clock alone never releases the bucket.
		bk.reason = holdNoCanary
		return bucketOutcome{hold: holdNoCanary}
	}
	if bk.state == breakerReleasing && noCanary && in.sample.probed < sampleMinimum {
		// No canary and no sample to judge (outside a sweep there is none): no evidence the provider works, so the
		// drain waits, its rows held, for a sweep that samples it (SM12-47), or for an operator to force-heal them
		// (see forceRelease).
		bk.reason = holdNoCanary
		return bucketOutcome{hold: holdNoCanary}
	}
	if bk.state == breakerReleasing && noCanary && !in.sample.passes() {
		// A drain, not a release: with no canary the sweep's sample is its only evidence, and a broken one is new
		// evidence, so the bucket trips again as no_canary and only a later passing sample releases it.
		return b.tripLocked(bk, now, cutoff, in.runID, holdNoCanary)
	}
	if releasing {
		if err := bk.transition(breakerReleasing, now, in.runID, holdNone); err != nil {
			return bucketOutcome{hold: holdTripped}
		}
		return bucketOutcome{released: true, draining: true}
	}
	if bk.state == breakerReleasing {
		bk.reason = holdNone // the drain goes on: a no_canary hold of an earlier run is over
	}
	return bucketOutcome{}
}

// holdOf is why a tripped bucket holds: the reason it was tripped or last held for.
func holdOf(bk *bucketBreaker) holdReason {
	if bk.reason == holdNone {
		return holdTripped
	}
	return bk.reason
}

// forceRelease closes a tripped bucket on an operator's say-so, but only one held as no_canary: that is the one
// hold waiting for a sweep or an operator. A bucket a canary or the threshold tripped is not released, since a
// force is no evidence the provider works. A releasing bucket is never closed here: its held rows would trip it
// again on the next sweep (SM12-25); a drain held as no_canary ends by force-healing its held entries, after which
// the next complete sweep closes it (settleDrained). It reports whether the bucket was released and, when it was
// open and stays so, why it is held.
func (b *breaker) forceRelease(key Bucket) (bool, holdReason) {
	b.mu.Lock()
	defer b.mu.Unlock()
	bk := b.buckets[key]
	if bk == nil || bk.state != breakerTripped {
		return false, holdNone
	}
	if bk.reason != holdNoCanary {
		return false, bk.reason
	}
	now := b.now()
	released := bk.transition(breakerReleasing, now, "", holdNone) == nil &&
		bk.transition(breakerClosed, now, "", holdNone) == nil
	return released, bk.reason
}

// settle closes every releasing bucket of keys that no held row names (held, see Service.heldBuckets): nothing is
// left to drain.
func (b *breaker) settle(held map[string]bool, keys ...Bucket) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	for _, key := range keys {
		if bk := b.buckets[key]; bk != nil && bk.state == breakerReleasing && !held[key.String()] {
			_ = bk.transition(breakerClosed, now, "", holdNone)
		}
	}
}

// settleDrained closes, after a sweep that probed every due candidate, every releasing bucket of a provider the
// sweep probed that holds no entry the caps left for a later run: the sweep re-probed its held entries (held rows are
// always due) and admitted every one still broken. A held row outside the candidates (its media left the Arr) is
// never re-probed, so it must not keep the bucket releasing forever. Only a bucket the sweep drained
// closes: one its plan judged draining, or, with no entry of it pending, one releasing when the heals began
// (wasReleasing). A bucket released while the sweep held its entries keeps them (SM12-32).
func (b *breaker) settleDrained(
	probed map[string]int, plan map[Bucket]bucketOutcome, wasReleasing, undrained map[Bucket]bool,
	waiting map[string]bool,
) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	for key, bk := range b.buckets {
		out, judged := plan[key]
		drained := out.draining || (!judged && wasReleasing[key])
		if bk.state == breakerReleasing && drained && probed[key.Provider] > 0 && !undrained[key] &&
			!waiting[key.String()] {
			_ = bk.transition(breakerClosed, now, "", holdNone)
		}
	}
}

// releasing names the buckets that are releasing now.
func (b *breaker) releasing() map[Bucket]bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[Bucket]bool)
	for key, bk := range b.buckets {
		if bk.state == breakerReleasing {
			out[key] = true
		}
	}
	return out
}

// tryAdmit starts the heals in items if every bucket and the total are under their caps, in the run so far
// (usage, nil outside a run) and in the rolling window. A bucket (and the total) admits an entry that fits under its
// cap, and an entry bigger than the cap only when empty, so it still heals once but never carries a bucket or the
// total past the cap (SM12-46).
func (b *breaker) tryAdmit(items []healItem, usage *runUsage) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.settings()
	now := b.now()
	b.pruneLedgerLocked(now, s)

	cost := make(map[Bucket]int, len(items))
	for _, item := range items {
		cost[item.bucket] += item.units
	}
	total := 0
	perBucket := make(map[Bucket]int)
	for _, rec := range b.ledger {
		total += rec.units
		perBucket[rec.bucket] += rec.units
	}
	full := func(have, cost, limit int) bool { return have >= limit || (have > 0 && have+cost > limit) }
	all := 0
	for _, item := range items {
		all += item.units
	}
	if full(total, all, s.CapPerRun) || (usage != nil && full(usage.total, all, s.CapPerRun)) {
		return false
	}
	for key, units := range cost {
		if full(perBucket[key], units, s.CapPerBucket) ||
			(usage != nil && full(usage.perBucket[key], units, s.CapPerBucket)) {
			return false
		}
	}
	b.recordLocked(now, items, usage)
	return true
}

// recordForced counts heals an operator forced past the breaker, so the caps still see them.
func (b *breaker) recordForced(items []healItem, usage *runUsage) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.recordLocked(b.now(), items, usage)
}

// refund takes back heals that were admitted but never started, newest first: the caps count only deletions.
func (b *breaker) refund(items []healItem) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, item := range items {
		remaining := item.units
		for i := len(b.ledger) - 1; i >= 0 && remaining > 0; i-- {
			rec := &b.ledger[i]
			if rec.bucket != item.bucket {
				continue
			}
			taken := min(rec.units, remaining)
			rec.units -= taken
			remaining -= taken
		}
	}
	b.ledger = slices.DeleteFunc(b.ledger, func(rec healRecord) bool { return rec.units <= 0 })
}

func (b *breaker) recordLocked(now time.Time, items []healItem, usage *runUsage) {
	for _, item := range items {
		b.ledger = append(b.ledger, healRecord{at: now, bucket: item.bucket, units: item.units})
		if usage != nil {
			usage.total += item.units
			usage.perBucket[item.bucket] += item.units
		}
	}
}

func (b *breaker) pruneLedgerLocked(now time.Time, s config.BreakerSettings) {
	cutoff := now.Add(-s.Window)
	b.ledger = slices.DeleteFunc(b.ledger, func(rec healRecord) bool { return rec.at.Before(cutoff) })
}

// seed restores one heal from before a restart into the ledger and the window.
func (b *breaker) seed(at time.Time, key Bucket, subject, jobID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ledger = append(b.ledger, healRecord{at: at, bucket: key, units: 1})
	b.bucketLocked(key).confirmed[subject] = &confirmation{at: at, from: sighting{source: sourceSeed, runID: jobID}}
}

// BucketStatus is the observable state of one bucket.
type BucketStatus struct {
	Provider string    `json:"provider"`
	Class    Class     `json:"class"`
	State    string    `json:"state"`
	Since    time.Time `json:"since,omitzero"`
	Reason   string    `json:"reason,omitempty"`
	// Hint says what a held bucket is waiting for, when that is not obvious.
	Hint string `json:"hint,omitempty"`
}

// status lists the buckets that are not closed.
func (b *breaker) status() []BucketStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []BucketStatus
	for key, bk := range b.buckets {
		if bk.state == breakerClosed {
			continue
		}
		out = append(out, BucketStatus{
			Provider: key.Provider,
			Class:    key.Class,
			State:    string(bk.state),
			Since:    bk.since,
			Reason:   string(bk.reason),
			Hint:     bk.reason.hint(),
		})
	}
	slices.SortFunc(out, func(a, c BucketStatus) int {
		return cmp.Or(cmp.Compare(a.Provider, c.Provider), cmp.Compare(a.Class, c.Class))
	})
	return out
}
