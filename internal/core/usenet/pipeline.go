package usenet

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/usenet/gate"
	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
	"github.com/sirrobot01/decypharr/internal/core/usenet/verdict"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
)

const (
	defaultConnections = 8

	reasonNoID       = "a manifest ID is required"
	reasonUnreadable = "unreadable NZB"
	reasonPanic      = "the parser panicked"
	reasonUnstored   = "the manifest could not be stored"
)

type ManifestWriter interface {
	Write(manifest meta.Manifest) error
}

type Config struct {
	Budget      time.Duration
	Connections int
}

type Pipeline struct {
	articles  Articles
	manifests ManifestWriter
	config    Config
}

func NewPipeline(articles Articles, manifests ManifestWriter, cfg Config) (*Pipeline, error) {
	if articles == nil || manifests == nil {
		return nil, errors.New("usenet: an article source and a manifest writer are required")
	}
	if cfg.Connections <= 0 {
		cfg.Connections = defaultConnections
	}
	return &Pipeline{articles: articles, manifests: manifests, config: cfg}, nil
}

type Request struct {
	ID       string
	Filename string
	Content  []byte
	Password string
	Rules    Rules
}

type ReleaseFile struct {
	Name      string
	RelPath   string
	SizeBytes int64
}

type PipelineResult struct {
	NZBMetaID      string
	Files          []ReleaseFile
	ReleaseVerdict outcome.ReleaseVerdict
	FailureReason  string
	Retryable      bool
}

func failure(reason string) PipelineResult { return PipelineResult{FailureReason: reason} }

func (p *Pipeline) Run(ctx context.Context, request Request) PipelineResult {
	var result PipelineResult
	func() {
		defer func() {
			if recover() != nil {
				result = failure(reasonPanic)
			}
		}()
		result = p.run(ctx, request)
	}()
	return result
}

type release struct {
	name     string
	title    string
	posted   time.Time
	findings []finding
}

func (p *Pipeline) run(ctx context.Context, request Request) PipelineResult {
	if request.ID == "" {
		return failure(reasonNoID)
	}
	if p.config.Budget > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, p.config.Budget)
		defer cancel()
	}
	document, err := manifest.Decode(bytes.NewReader(request.Content))
	if err != nil {
		return failure(reasonUnreadable + ": " + err.Error())
	}
	parsed := p.parse(ctx, request, document)
	expired := ctx.Err() != nil
	found, reason := verdict.Reduce(outcomes(parsed.findings, expired))
	if reason != "" {
		retryable := expired || found == (outcome.ReleaseVerdict{}) && incomplete(parsed.findings)
		return PipelineResult{ReleaseVerdict: found, FailureReason: reason, Retryable: retryable}
	}
	return p.store(request, parsed)
}

func (p *Pipeline) parse(ctx context.Context, request Request, document *manifest.Manifest) release {
	filename, inName := manifest.SplitPassword(request.Filename)
	out := release{name: releaseName(filename, document.Metadata), title: document.Metadata["title"]}
	if document.NewestDate > 0 {
		out.posted = time.Unix(int64(document.NewestDate), 0).UTC()
	}
	passwords := passwordCandidates(slices.Concat([]string{request.Password}, document.Passwords, []string{inName})...)
	stage := &run{
		session:   newSession(p.articles, p.config.Connections),
		rules:     request.Rules,
		passwords: passwords,
	}
	candidates := screen(group(stage.sniff(ctx, document.Files)), request.Rules, out.name)
	out.findings = make([]finding, len(candidates))
	panicked := func(i int) { out.findings[i] = candidates[i].rejected(reasonPanic) }
	each(len(candidates), panicked, func(i int) {
		out.findings[i] = stage.probe(ctx, candidates[i])
	})
	return out
}

func outcomes(findings []finding, expired bool) []verdict.ProbeOutcome {
	out := make([]verdict.ProbeOutcome, 0, len(findings)+1)
	for _, found := range findings {
		out = append(out, verdict.ProbeOutcome{
			Candidate:          found.candidate,
			Answer:             found.answer,
			Gate:               found.gate,
			BudgetExpired:      expired,
			PostFilterSurvived: !found.excluded,
		})
	}
	if expired && len(out) == 0 {
		out = append(out, verdict.ProbeOutcome{BudgetExpired: true})
	}
	return out
}

func incomplete(findings []finding) bool {
	return slices.ContainsFunc(findings, func(f finding) bool { return f.gate.Status() == gate.StatusIncomplete })
}

func (p *Pipeline) store(request Request, parsed release) PipelineResult {
	document := meta.Manifest{
		ID:         request.ID,
		Name:       parsed.name,
		Title:      parsed.title,
		DatePosted: parsed.posted,
	}
	result := PipelineResult{NZBMetaID: request.ID}
	taken := map[string]bool{}
	for _, found := range parsed.findings {
		for _, file := range found.files {
			file.Name = unique(file.Name, taken)
			document.Files = append(document.Files, file)
			document.TotalSize += file.Size
			document.Groups = union(document.Groups, file.Groups)
			document.Password = cmp.Or(document.Password, file.Password)
			result.Files = append(result.Files, ReleaseFile{Name: file.Name, RelPath: file.Name, SizeBytes: file.Size})
		}
	}
	if err := p.manifests.Write(document); err != nil {
		return PipelineResult{FailureReason: reasonUnstored + ": " + err.Error(), Retryable: true}
	}
	return result
}

func unique(name string, taken map[string]bool) string {
	ext := path.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	out := name
	for n := 2; taken[out]; n++ {
		out = fmt.Sprintf("%s (%d)%s", stem, n, ext)
	}
	taken[out] = true
	return out
}

func union(current, more []string) []string {
	for _, value := range more {
		if !slices.Contains(current, value) {
			current = append(current, value)
		}
	}
	return current
}
