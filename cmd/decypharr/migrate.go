package decypharr

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/migrate"
	"github.com/sirrobot01/decypharr/pkg/service"
)

const MigrateCommand = "migrate"

type migrateFlags struct {
	dataDir  string
	from     string
	to       string
	nzbMeta  string
	unproven string
	dryRun   bool
	verify   bool
}

func parseMigrateFlags(dataDir string, args []string, out io.Writer) (migrateFlags, error) {
	var held migrateFlags
	flags := flag.NewFlagSet("decypharr "+MigrateCommand, flag.ContinueOnError)
	flags.SetOutput(out)
	flags.StringVar(&held.dataDir, "config", dataDir, "path to the data folder")
	flags.StringVar(&held.from, "from", "", "legacy store folder (default <data folder>/db)")
	flags.StringVar(&held.to, "to", "", "database to write; it must not exist (default <data folder>/"+
		service.DatabaseName+")")
	flags.StringVar(&held.nzbMeta, "nzb-meta", "", "folder to read NZB manifests from "+
		"(default <data folder>/usenet/meta, the only folder the server reads)")
	flags.StringVar(&held.unproven, "unproven", "",
		"what to do with items whose completion is not proven: migrate or skip (default: refuse to migrate)")
	flags.BoolVar(&held.dryRun, "dry-run", false, "report what would be migrated without writing anything")
	flags.BoolVar(&held.verify, "verify", false, "compare an already migrated database with the legacy store")
	if err := flags.Parse(args); err != nil {
		return migrateFlags{}, err
	}
	if flags.NArg() > 0 {
		return migrateFlags{}, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	return held, nil
}

func (f migrateFlags) options(cfg *config.Config) (migrate.Options, error) {
	mountRoot, err := service.MountRoot(cfg)
	if err != nil {
		return migrate.Options{}, err
	}
	return migrate.Options{
		FromDir:          cmp.Or(f.from, service.LegacyStoreDir(cfg)),
		ToDB:             cmp.Or(f.to, service.DatabasePath(cfg)),
		NZBMetaDir:       cmp.Or(f.nzbMeta, service.ManifestDir(cfg)),
		ServedNZBMetaDir: service.ManifestDir(cfg),
		MountRoot:        mountRoot,
		FolderNaming:     string(cfg.FolderNaming),
		AccountID:        config.DebridAccountID,
		Unproven:         migrate.UnprovenPolicy(f.unproven),
		DryRun:           f.dryRun,
		Verify:           f.verify,
	}, nil
}

func Migrate(ctx context.Context, dataDir string, args []string, lookup config.LookupEnv, out io.Writer) error {
	held, err := parseMigrateFlags(dataDir, args, out)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	if held.dataDir, err = filepath.Abs(held.dataDir); err != nil {
		return err
	}
	cfg, err := config.LoadReadOnly(held.dataDir, lookup)
	if err != nil {
		return fmt.Errorf("configuration error: %w", err)
	}
	options, err := held.options(cfg)
	if err != nil {
		return err
	}
	report, err := migrate.Run(ctx, options)
	_, printErr := io.WriteString(out, report.Format())
	return errors.Join(err, printErr)
}
