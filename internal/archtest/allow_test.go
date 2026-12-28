package archtest_test

import (
	"maps"
	"slices"
	"strconv"
)

// beyond holds each key to exactly the count its allowlist records, so a new occurrence fails and so does an entry
// that the code no longer needs: allowlists only shrink.
func beyond(hits []hit, allowed map[string]int) []string {
	found := map[string][]string{}
	for _, h := range hits {
		found[h.key] = append(found[h.key], h.finding)
	}
	var out []string
	for _, key := range slices.Sorted(maps.Keys(found)) {
		if len(found[key]) <= allowed[key] {
			continue
		}
		for _, finding := range found[key] {
			out = append(out, finding+" ("+strconv.Itoa(len(found[key]))+" here, "+
				strconv.Itoa(allowed[key])+" allowed)")
		}
	}
	for _, key := range slices.Sorted(maps.Keys(allowed)) {
		if len(found[key]) < allowed[key] {
			out = append(out, key+": stale allowlist entry, "+strconv.Itoa(allowed[key])+" allowed and "+
				strconv.Itoa(len(found[key]))+" present; lower or drop it")
		}
	}
	return out
}

func allowlists() map[string]map[string]int {
	return map[string]map[string]int{
		"sleeps":         productionSleeps(),
		"test sleeps":    testSleeps(),
		"generated code": generatedFiles(),
		"release files":  releaseFiles(),
		"dependencies":   dependencies(),
	}
}

func productionSleeps() map[string]int {
	return map[string]int{
		"internal/retry/retry.go":          1,
		"internal/testutil/nntpd/nntpd.go": 2,
		"pkg/debrid/types/options.go":      1,
	}
}

func testSleeps() map[string]int {
	return map[string]int{
		"cmd/decypharr/build_internal_test.go":               1,
		"cmd/decypharr/generation_internal_test.go":          2,
		"internal/buffer/buffer_internal_test.go":            2,
		"internal/nntp/acquire_internal_test.go":             1,
		"internal/nntp/handoff_internal_test.go":             3,
		"internal/nntp/pool_bench_internal_test.go":          3,
		"internal/nntp/stat_pipeline_internal_test.go":       1,
		"internal/task/keyed/property_test.go":               3,
		"internal/task/slice_test.go":                        2,
		"internal/task/task_test.go":                         1,
		"pkg/arr/reacquire/service_internal_test.go":         2,
		"pkg/debrid/types/profile_test.go":                   1,
		"pkg/manager/entry_property_internal_test.go":        1,
		"pkg/manager/give_up_internal_test.go":               1,
		"pkg/manager/holder_property_internal_test.go":       3,
		"pkg/manager/placement_verdict_internal_test.go":     2,
		"pkg/manager/placements_internal_test.go":            1,
		"pkg/manager/status_timeout_internal_test.go":        1,
		"pkg/mount/dfs/vfs/hotpath_internal_test.go":         3,
		"pkg/server/start_internal_test.go":                  2,
		"pkg/usenet/fs/reader/fetcher_internal_test.go":      2,
		"pkg/usenet/fs/reader/poolpressure_internal_test.go": 1,
		"pkg/usenet/parser/7z_rar_volumes_internal_test.go":  1,
		"pkg/usenet/parser/article_source_internal_test.go":  1,
	}
}

func generatedFiles() map[string]int {
	return map[string]int{
		"pkg/storage/storage.pb.go": 1,
		"pkg/usenet/nzb.pb.go":      1,
	}
}

func syntheticNZBs() map[string]string {
	return map[string]string{
		"pkg/usenet/manifest/testdata/merged-subjects.nzb": "c0a11491ad05541f7f0ba92ba89542d2" +
			"3ca9c2aebd5527b4999a32878c0c20c3",
		"pkg/usenet/manifest/testdata/pretty-printed.nzb": "8b407f6590c86d420c65d1683793ea8b" +
			"81a916f9d655c2bf82f706509c9424f0",
	}
}

func releaseFiles() map[string]int {
	out := map[string]int{}
	for name := range syntheticNZBs() {
		out[name] = 1
	}
	return out
}

func dependencies() map[string]int {
	out := map[string]int{}
	for _, name := range []string{
		"github.com/Tensai75/nzbparser",
		"github.com/Tensai75/subjectparser",
		"github.com/anacrolix/torrent",
		"github.com/cavaliergopher/grab/v3",
		"github.com/go-chi/chi/v5",
		"github.com/go-co-op/gocron/v2",
		"github.com/gorilla/sessions",
		"github.com/hanwen/go-fuse/v2",
		"github.com/hashicorp/go-retryablehttp",
		"github.com/javi11/sevenzip",
		"github.com/klauspost/compress",
		"github.com/mnightingale/rapidyenc",
		"github.com/puzpuzpuz/xsync/v4",
		"github.com/robfig/cron/v3",
		"github.com/rs/zerolog",
		"github.com/sirrobot01/appendstore",
		"github.com/sirrobot01/facetfs",
		"github.com/sirrobot01/hearsay",
		"github.com/sourcegraph/conc",
		"github.com/winfsp/cgofuse",
		"go.uber.org/ratelimit",
		"go4.org",
		"golang.org/x/crypto",
		"golang.org/x/net",
		"golang.org/x/sync",
		"golang.org/x/sys",
		"google.golang.org/protobuf",
		"gopkg.in/natefinch/lumberjack.v2",
		"@tailwindcss/vite",
		"bootstrap-icons",
		"daisyui",
		"happy-dom",
		"tailwindcss",
		"vite",
		"vitest",
	} {
		out[name] = 1
	}
	return out
}
