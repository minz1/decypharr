package migrate

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

type Skip struct {
	ID     string
	Name   string
	Reason string
}

type Warning struct {
	ID     string
	Reason string
}

type Report struct {
	Scanned            int
	MigratedItems      int
	MigratedFiles      int
	MigratedPlacements int
	Skipped            []Skip
	Warnings           []Warning
	Blocked            []Warning
	DryRun             bool
	Verified           bool
}

type BlockedError struct {
	Count int
}

func (e *BlockedError) Error() string {
	return fmt.Sprintf("%d problems block the migration; nothing was written", e.Count)
}

const (
	SkipUndecodable   = "undecodable record"
	SkipProtocol      = "unknown protocol"
	SkipDuplicate     = "duplicate id"
	SkipFailed        = "failed"
	SkipQueued        = "queued"
	SkipDownloading   = "downloading"
	SkipActive        = "grab still active"
	SkipNotCompleted  = "not completed"
	SkipNoEvidence    = "completion not proven"
	SkipNoFiles       = "no files"
	SkipDeleted       = "every file is deleted"
	SkipNoPlacement   = "no valid placement"
	SkipNoUsable      = "no usable placement"
	SkipNoManifest    = "no NZB metadata id"
	SkipNeverFinished = "completed grab without a library record"
)

func (r *Report) SkipCounts() map[string]int {
	counts := map[string]int{}
	for _, skip := range r.Skipped {
		counts[skip.Reason]++
	}
	return counts
}

func (r *Report) Format() string {
	var out strings.Builder
	verb := "Migrated"
	if r.DryRun {
		out.WriteString("Dry run: the legacy store and the target database are untouched.\n")
	}
	if r.DryRun || len(r.Blocked) > 0 {
		verb = "Would migrate"
	}
	fmt.Fprintf(&out, "Scanned %d legacy records\n", r.Scanned)
	fmt.Fprintf(&out, "%s %d items, %d files, %d placements\n",
		verb, r.MigratedItems, r.MigratedFiles, r.MigratedPlacements)
	if r.Verified {
		out.WriteString("Verified: the database matches the legacy library\n")
	} else {
		out.WriteString("Verified: no\n")
	}
	writeProblems(&out, "Blocking", r.Blocked)
	fmt.Fprintf(&out, "Skipped: %d\n", len(r.Skipped))
	counts := r.SkipCounts()
	for _, reason := range slices.Sorted(maps.Keys(counts)) {
		fmt.Fprintf(&out, "  %d  %s\n", counts[reason], reason)
	}
	for _, skip := range r.Skipped {
		fmt.Fprintf(&out, "  - %s %q: %s\n", skip.ID, skip.Name, skip.Reason)
	}
	writeProblems(&out, "Warnings", r.Warnings)
	return out.String()
}

func (r *Report) skip(id, name, reason string) {
	r.Skipped = append(r.Skipped, Skip{ID: id, Name: name, Reason: reason})
}

func (r *Report) warnf(id, format string, args ...any) {
	r.Warnings = append(r.Warnings, Warning{ID: id, Reason: fmt.Sprintf(format, args...)})
}

func (r *Report) blockf(id, format string, args ...any) {
	r.Blocked = append(r.Blocked, Warning{ID: id, Reason: fmt.Sprintf(format, args...)})
}

func writeProblems(out *strings.Builder, title string, problems []Warning) {
	fmt.Fprintf(out, "%s: %d\n", title, len(problems))
	for _, problem := range problems {
		fmt.Fprintf(out, "  - %s: %s\n", problem.ID, problem.Reason)
	}
}
