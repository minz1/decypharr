package qbit

import (
	"cmp"
	"slices"
	"strconv"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/api"
)

func filtered(filter string) func(state string) bool {
	in := func(states ...string) func(string) bool {
		return func(state string) bool { return slices.Contains(states, state) }
	}
	switch filter {
	case "downloading":
		return in(stateQueued, stateDownloading)
	case "completed", "paused", "stopped":
		return in(stateCompleted)
	case "resumed", "running":
		return in(stateQueued, stateDownloading, stateMoving, stateError)
	case "active":
		return in(stateDownloading, stateMoving)
	case "inactive":
		return in(stateQueued, stateCompleted, stateError)
	case "errored":
		return in(stateError)
	case "moving":
		return in(stateMoving)
	case "seeding", "stalled", "stalled_uploading", "stalled_downloading", "checking":
		return in()
	}
	return func(string) bool { return true }
}

func by[T cmp.Ordered](field func(torrent) T) func(a, b torrent) int {
	return func(a, b torrent) int { return cmp.Compare(field(a), field(b)) }
}

func comparators() map[string]func(a, b torrent) int {
	return map[string]func(a, b torrent) int{
		"name":          by(func(t torrent) string { return strings.ToLower(t.Name) }),
		"hash":          by(func(t torrent) string { return t.Hash }),
		"state":         by(func(t torrent) string { return t.State }),
		"category":      by(func(t torrent) string { return t.Category }),
		"save_path":     by(func(t torrent) string { return t.SavePath }),
		"content_path":  by(func(t torrent) string { return t.ContentPath }),
		"size":          by(func(t torrent) int64 { return t.Size }),
		"progress":      by(func(t torrent) float64 { return t.Progress }),
		"eta":           by(func(t torrent) int64 { return t.Eta }),
		"amount_left":   by(func(t torrent) int64 { return t.AmountLeft }),
		"downloaded":    by(func(t torrent) int64 { return t.Downloaded }),
		"added_on":      by(func(t torrent) int64 { return t.AddedOn }),
		"completion_on": by(func(t torrent) int64 { return t.CompletionOn }),
	}
}

func arrange(entries []torrent, c call) []torrent {
	if compare, known := comparators()[c.form.Value("sort")]; known {
		if strings.EqualFold(c.form.Value("reverse"), "true") {
			forward := compare
			compare = func(a, b torrent) int { return forward(b, a) }
		}
		slices.SortStableFunc(entries, compare)
	}
	return api.Page(entries, number(c, "offset"), number(c, "limit"))
}

func number(c call, key string) int {
	value, err := strconv.Atoi(c.form.Value(key))
	if err != nil {
		return 0
	}
	return value
}
