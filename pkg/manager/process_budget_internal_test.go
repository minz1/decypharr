package manager

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet"
	"github.com/sirrobot01/decypharr/pkg/usenet/parser"
)

const processBudget = time.Minute

func processTaking(
	takes time.Duration,
	ended func(error),
) func(context.Context, *parser.Parsed) (*storage.NZB, usenet.ProcessResult, error) {
	return func(ctx context.Context, _ *parser.Parsed) (*storage.NZB, usenet.ProcessResult, error) {
		select {
		case <-ctx.Done():
			ended(ctx.Err())
			return nil, usenet.ProcessResult{}, ctx.Err()
		case <-time.After(takes):
			ended(nil)
		}
		files := []storage.NZBFile{{Name: "Show.mkv", Size: 1}}
		return &storage.NZB{ID: "nzb-1", Files: files}, usenet.ProcessResult{}, nil
	}
}

func assertProcessEnds(t *testing.T, takes, ends time.Duration, fails bool) {
	t.Helper()
	parsed := func(context.Context, string, string, []byte, string) (*parser.Parsed, error) {
		return &parser.Parsed{NZB: &storage.NZB{ID: "nzb-1", Name: "Show.S01"}, Groups: parsedGroups()}, nil
	}
	m, call := newParseChildCallWith(t, parsed, oneFile(48*time.Hour))
	m.usenetTimeout = processBudget
	started := time.Now()
	var took time.Duration
	var cause error
	m.processNZBFunc = processTaking(takes, func(err error) { took, cause = time.Since(started), err })

	msg := m.parseChild(t.Context(), call)

	if took != ends || errors.Is(cause, context.DeadlineExceeded) != fails {
		t.Fatalf("process ended after %v with %v, want %v", took, cause, ends)
	}
	if msg.ev == nil || strings.HasPrefix(msg.ev.Reason, "failed to process nzb: ") != fails {
		t.Fatalf("parse result = %+v, want failed %v", msg.ev, fails)
	}
}

func TestProcessGetsExactlyTheUsenetTimeout(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		takes, ends time.Duration
		fails       bool
	}{
		{"returns within the budget", processBudget - time.Second, processBudget - time.Second, false},
		{"blocks past the budget", 3 * processBudget, processBudget, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) { assertProcessEnds(t, tc.takes, tc.ends, tc.fails) })
		})
	}
}
