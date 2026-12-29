package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/usenet"
	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/task"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
)

const (
	exitError = 1
	exitUsage = 2

	manifestID  = "test-parser"
	stopTimeout = 10 * time.Second
	ruleWidth   = 80
	bytesPerMB  = 1024 * 1024
	bytesPerGB  = 1024 * bytesPerMB
)

var errUsage = errors.New("usage")

func main() {
	output := zerolog.ConsoleWriter{Out: os.Stdout, TimeFormat: time.RFC3339}
	log := zerolog.New(output).With().Timestamp().Logger()
	zerolog.SetGlobalLevel(zerolog.DebugLevel)

	err := run(os.Args[1:], os.Stdout, log)
	switch {
	case errors.Is(err, errUsage):
		os.Exit(exitUsage)
	case err != nil:
		log.Error().Err(err).Msg("Parser test failed")
		os.Exit(exitError)
	}
}

func run(args []string, w io.Writer, log zerolog.Logger) error {
	fs := flag.NewFlagSet("test-parser", flag.ContinueOnError)
	localOnly := fs.Bool("local-only", false, "decode the local NZB manifest without connecting to NNTP")
	fs.Usage = func() {
		_, _ = fmt.Fprintln(fs.Output(), "Usage: test-parser [-local-only] <nzb-file>")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return errUsage
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return errUsage
	}

	nzbFile := fs.Arg(0)
	content, err := os.ReadFile(nzbFile)
	if err != nil {
		return fmt.Errorf("read NZB file %s: %w", nzbFile, err)
	}
	if *localOnly {
		started := time.Now()
		decoded, decodeErr := manifest.Decode(bytes.NewReader(content))
		if decodeErr != nil {
			return fmt.Errorf("decode local NZB manifest %s: %w", nzbFile, decodeErr)
		}
		printManifestSummary(w, nzbFile, decoded, time.Since(started))
		return nil
	}
	return parseAndProcess(w, log, nzbFile, content)
}

type kept struct{ manifest meta.Manifest }

func (k *kept) Write(manifest meta.Manifest) error {
	k.manifest = manifest
	return nil
}

type counted struct {
	usenet.Articles

	fetches, stats, bytes atomic.Int64
}

func (c *counted) Fetch(ctx context.Context, messageID string) (usenet.Article, nntp.Answer, error) {
	c.fetches.Add(1)
	article, answer, err := c.Articles.Fetch(ctx, messageID)
	c.bytes.Add(int64(len(article.Data)))
	return article, answer, err
}

func (c *counted) Stat(ctx context.Context, messageID string) (nntp.Answer, error) {
	c.stats.Add(1)
	return c.Articles.Stat(ctx, messageID)
}

func parseAndProcess(w io.Writer, log zerolog.Logger, nzbFile string, content []byte) error {
	cfg, err := config.Load("data/", os.LookupEnv)
	if err != nil {
		return fmt.Errorf("load configuration: %w", err)
	}
	root := task.NewRoot(context.Background(), "test-parser", log)
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), stopTimeout)
		defer cancel()
		if stopErr := root.Stop(stopCtx); stopErr != nil {
			log.Warn().Err(stopErr).Msg("Failed to stop NNTP client")
		}
	}()
	client, err := nntp.NewClient(root.Child("nntp"), cfg, log)
	if err != nil {
		return fmt.Errorf("create NNTP client: %w", err)
	}

	articles, stored := &counted{Articles: usenet.NewNNTPArticles(client)}, &kept{}
	pipeline, err := usenet.NewPipeline(articles, stored,
		usenet.Config{Connections: cfg.Usenet.ProcessingMaxConnections})
	if err != nil {
		return err
	}
	started := time.Now()
	result := pipeline.Run(context.Background(), usenet.Request{
		ID: manifestID, Filename: filepath.Base(nzbFile), Content: content,
		Rules: usenet.Rules{
			Allowed: cfg.AllowedExt, MinSize: cfg.GetMinFileSize(), MaxSize: cfg.GetMaxFileSize(),
			AllowSamples: cfg.AllowSamples,
		},
	})
	elapsed := time.Since(started)
	printArticles(w, articles)
	if len(result.Files) == 0 {
		return fmt.Errorf("process NZB: %s (verdict %v)", result.FailureReason, result.ReleaseVerdict.Kind())
	}
	printFileSummary(w, &stored.manifest, elapsed)
	log.Info().Msg("Parser test completed successfully")
	return nil
}

func printFileSummary(w io.Writer, nzb *meta.Manifest, elapsed time.Duration) {
	_, _ = fmt.Fprintln(w, strings.Repeat("=", ruleWidth))
	_, _ = fmt.Fprintln(w, "FILE SUMMARY")
	_, _ = fmt.Fprintln(w, strings.Repeat("=", ruleWidth))
	_, _ = fmt.Fprintf(w, "Name:          %s\n", nzb.Name)
	_, _ = fmt.Fprintf(w, "Total Size:    %.2f GB\n", float64(nzb.TotalSize)/bytesPerGB)
	_, _ = fmt.Fprintf(w, "Logical Files: %d\n", len(nzb.Files))
	_, _ = fmt.Fprintf(w, "Elapsed:       %s\n", elapsed.Round(time.Microsecond))

	for i, file := range nzb.Files {
		_, _ = fmt.Fprintf(w, "\n[%d] %s\n", i+1, file.Name)
		_, _ = fmt.Fprintf(w, "    Size:         %.2f MB (%d bytes)\n", float64(file.Size)/bytesPerMB, file.Size)
		_, _ = fmt.Fprintf(w, "    Segments:     %d\n", len(file.Segments))
		_, _ = fmt.Fprintf(w, "    Password:     %s\n", passwordStatus(file.Password))
		if file.InternalPath != "" {
			_, _ = fmt.Fprintf(w, "    Internal:     %s\n", file.InternalPath)
		}
		if file.Stored {
			_, _ = fmt.Fprintln(w, "    Compression:  Stored (seekable)")
		} else {
			_, _ = fmt.Fprintln(w, "    Compression:  Compressed")
		}

		zeroBytes := 0
		for _, segment := range file.Segments {
			if segment.Bytes <= 0 {
				zeroBytes++
			}
		}
		if zeroBytes > 0 {
			_, _ = fmt.Fprintf(w, "    Zero-byte segments: %d\n", zeroBytes)
		}
	}
}

func printArticles(w io.Writer, articles *counted) {
	_, _ = fmt.Fprintf(w, "\nArticle traffic\n")
	_, _ = fmt.Fprintf(w, "    BODY requests: %d\n", articles.fetches.Load())
	_, _ = fmt.Fprintf(w, "    STAT requests: %d\n", articles.stats.Load())
	_, _ = fmt.Fprintf(w, "    Bytes fetched: %d\n", articles.bytes.Load())
}

func printManifestSummary(w io.Writer, filename string, decoded *manifest.Manifest, elapsed time.Duration) {
	_, _ = fmt.Fprintln(w, strings.Repeat("=", ruleWidth))
	_, _ = fmt.Fprintln(w, "LOCAL MANIFEST SUMMARY")
	_, _ = fmt.Fprintln(w, strings.Repeat("=", ruleWidth))
	_, _ = fmt.Fprintf(w, "File:              %s\n", filename)
	_, _ = fmt.Fprintf(w, "Posted Files:      %d\n", len(decoded.Files))
	_, _ = fmt.Fprintf(w, "Available Segments: %d\n", decoded.Stats.AvailableSegments)
	_, _ = fmt.Fprintf(w, "Total Segments:    %d\n", decoded.Stats.TotalSegments)
	_, _ = fmt.Fprintf(w, "Reported Bytes:    %d\n", decoded.Stats.Bytes)
	_, _ = fmt.Fprintf(w, "Decode Time:       %s\n", elapsed.Round(time.Microsecond))
}

func passwordStatus(password string) string {
	if password == "" {
		return "None"
	}
	return "Protected (***)"
}
