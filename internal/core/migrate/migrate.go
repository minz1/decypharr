package migrate

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sirrobot01/decypharr/internal/config"
)

const DefaultCategory = "uncategorized"

type Options struct {
	FromDir          string
	ToDB             string
	DryRun           bool
	Verify           bool
	MountRoot        string
	FolderNaming     string
	NZBMetaDir       string
	DefaultCategory  string
	DefaultAccountID string
	AccountID        func(provider string) string
	Unproven         UnprovenPolicy
}

func Run(ctx context.Context, opts Options) (Report, error) {
	if err := opts.check(); err != nil {
		return Report{}, fmt.Errorf("migrate: %w", err)
	}
	if opts.Verify {
		return Verify(ctx, opts)
	}
	if !opts.DryRun {
		if err := vacant(opts.ToDB); err != nil {
			return Report{}, fmt.Errorf("migrate: %w", err)
		}
	}
	items, report, err := prepare(ctx, opts)
	report.DryRun = opts.DryRun
	if opts.DryRun {
		if occupied := vacant(opts.ToDB); occupied != nil {
			report.warnf(opts.ToDB, "a real run is refused: %v", occupied)
		}
	}
	if err != nil {
		return report, fmt.Errorf("migrate: %w", err)
	}
	if opts.DryRun {
		if err = rehearse(ctx, items); err != nil {
			return report, fmt.Errorf("migrate: dry run: %w", err)
		}
		return report, nil
	}
	if err = write(ctx, opts.ToDB, items); err != nil {
		return report, fmt.Errorf("migrate into %s: %w", opts.ToDB, err)
	}
	report.Verified = true
	return report, nil
}

func Verify(ctx context.Context, opts Options) (Report, error) {
	if err := opts.check(); err != nil {
		return Report{}, fmt.Errorf("verify: %w", err)
	}
	if _, err := os.Stat(opts.ToDB); err != nil {
		return Report{}, fmt.Errorf("verify: %w", err)
	}
	items, report, err := prepare(ctx, opts)
	if err != nil {
		return report, fmt.Errorf("verify: %w", err)
	}
	if err = check(ctx, opts.ToDB, items); err != nil {
		return report, fmt.Errorf("verify %s: %w", opts.ToDB, err)
	}
	report.Verified = true
	return report, nil
}

func prepare(ctx context.Context, opts Options) ([]Item, Report, error) {
	items, report, err := plan(ctx, opts)
	if err == nil && len(report.Blocked) > 0 {
		err = &BlockedError{Count: len(report.Blocked)}
	}
	return items, report, err
}

func (o Options) check() error {
	if err := o.checkValues(); err != nil {
		return err
	}
	from, err := resolve(o.FromDir)
	if err != nil {
		return err
	}
	to, err := resolve(o.ToDB)
	if err != nil {
		return err
	}
	if inside, relErr := filepath.Rel(from, to); relErr == nil && inside != ".." &&
		!strings.HasPrefix(inside, ".."+string(filepath.Separator)) {
		return errors.New("the target database is inside the legacy store directory")
	}
	return nil
}

func (o Options) checkValues() error {
	switch {
	case o.FromDir == "":
		return errors.New("no legacy store directory")
	case o.ToDB == "":
		return errors.New("no target database")
	case o.DryRun && o.Verify:
		return errors.New("a dry run writes nothing to verify")
	case o.MountRoot != "" && !filepath.IsAbs(o.MountRoot):
		return fmt.Errorf("the mount root %q is not absolute", o.MountRoot)
	case o.FolderNaming != "" && !slices.Contains(namings(), config.WebDavFolderNaming(o.FolderNaming)):
		return fmt.Errorf("unknown folder naming %q", o.FolderNaming)
	}
	switch o.Unproven {
	case UnprovenRefuse, UnprovenMigrate, UnprovenSkip:
		return nil
	}
	return fmt.Errorf("unknown policy %q for unproven items", o.Unproven)
}

func resolve(path string) (string, error) {
	full, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	existing, rest := full, ""
	for {
		resolved, linkErr := filepath.EvalSymlinks(existing)
		switch {
		case linkErr == nil:
			return filepath.Join(resolved, rest), nil
		case !errors.Is(linkErr, fs.ErrNotExist):
			return "", linkErr
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return full, nil
		}
		existing, rest = parent, filepath.Join(filepath.Base(existing), rest)
	}
}

func (o Options) defaultCategory() string {
	if o.DefaultCategory == "" {
		return DefaultCategory
	}
	return o.DefaultCategory
}

func (o Options) accountID(provider string) string {
	if o.AccountID != nil {
		if id := o.AccountID(provider); id != "" {
			return id
		}
	}
	return o.DefaultAccountID
}
