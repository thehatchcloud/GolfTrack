package main

import (
	"log/slog"
	"os"
	"path/filepath"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"

	"github.com/thehatchcloud/golftrack/pocketbase/internal/backup"
)

// registerBackup makes golftrack-pb own Litestream (#174), replacing the
// `litestream restore` / `litestream replicate -exec` steps entrypoint.sh used
// to run:
//
//   - before PocketBase opens the databases, any that are missing are
//     restored from the effective backup destination;
//   - once the server is listening, `litestream replicate` starts as a child
//     process with that destination's config;
//   - when the app exits, after the HTTP server has shut down, Litestream is
//     stopped (it does a final sync) and its rendered config is removed.
//
// The returned Supervisor's Apply swaps the destination at runtime, for the
// backup settings routes (#175).
func registerBackup(app *pocketbase.PocketBase) *backup.Supervisor {
	sup := &backup.Supervisor{Stdout: os.Stdout, Stderr: os.Stderr}

	effective := func(logger *slog.Logger, dataDir string) (backup.Effective, bool) {
		eff, err := backup.NewStore(dataDir).Effective()
		if err != nil {
			// A saved setting that can't be read is the admin's choice
			// gone wrong; don't fall back to the environment's.
			logger.Error("Backups are off: the saved backup setting can't be read", "error", err)
			return backup.Effective{}, false
		}
		return eff, true
	}

	app.OnBootstrap().BindFunc(func(e *core.BootstrapEvent) error {
		dataDir, err := filepath.Abs(e.App.DataDir())
		if err != nil {
			return err
		}
		sup.DataDir = dataDir
		// PocketBase's logger writes to the database, which isn't open yet,
		// so the restore logs through the default (stderr) logger.
		logger := slog.Default()
		if eff, ok := effective(logger, dataDir); ok {
			r := backup.Restorer{DataDir: dataDir, Logger: logger, Stdout: os.Stdout, Stderr: os.Stderr}
			if err := r.RestoreMissing(eff); err != nil {
				logger.Error("Database restore did not complete", "error", err)
			}
		}
		return e.Next()
	})

	app.OnServe().BindFunc(func(e *core.ServeEvent) error {
		if err := e.Next(); err != nil {
			return err
		}
		if eff, ok := effective(slog.Default(), sup.DataDir); ok {
			if err := sup.Apply(eff); err != nil {
				slog.Error("Backups are not running", "error", err)
			}
		}
		return nil
	})

	app.OnTerminate().BindFunc(func(e *core.TerminateEvent) error {
		// Let the HTTP server shut down first, then flush the last changes:
		// the same order as when Litestream wrapped the app.
		err := e.Next()
		sup.Shutdown()
		return err
	})

	return sup
}
