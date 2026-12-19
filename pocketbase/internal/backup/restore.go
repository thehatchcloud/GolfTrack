package backup

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
)

// Restorer brings back missing databases from the effective destination
// before PocketBase opens them. It replaces the restore step entrypoint.sh
// used to run.
type Restorer struct {
	// Binary is the Litestream executable; DefaultBinary when empty.
	Binary string

	// DataDir is the PocketBase data directory. It must be absolute.
	DataDir string

	Logger         *slog.Logger
	Stdout, Stderr io.Writer
}

// RestoreMissing restores every database in Databases whose file does not
// exist yet, from eff's destination. It must run before PocketBase opens the
// databases and while no Litestream is replicating them.
//
// It never stops the app from starting, matching entrypoint.sh: with no
// replica at the destination (`-if-replica-exists`) the database starts
// fresh, and a failed restore is logged and the database starts fresh too.
// The returned error is for logging.
//
// When the saved setting's credentials can't be decrypted, nothing is
// restored and an error says why: the admin chose that destination, so the
// app does not try the environment's instead. The supervisor will not start
// either, so the fresh database is not replicated over the backup.
func (r Restorer) RestoreMissing(eff Effective) error {
	if eff.Config.Kind == KindNone || eff.Config.Kind == "" {
		return nil
	}

	var missing []string
	for _, db := range Databases {
		p := filepath.Join(r.DataDir, db.File)
		if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
			missing = append(missing, p)
		} else if err != nil {
			return fmt.Errorf("check %s: %w", p, err)
		}
	}
	if len(missing) == 0 {
		return nil
	}

	if eff.NeedsCredentials {
		return fmt.Errorf("not restoring %v: the saved backup setting's credentials can't be decrypted (was %s changed?); enter them again on the backup settings page", missing, EnvSecretsKey)
	}

	bin := r.Binary
	if bin == "" {
		bin = DefaultBinary
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		return fmt.Errorf("not restoring %v: litestream not found: %w", missing, err)
	}

	runDir := RunDir(r.DataDir)
	rendered, err := Render(eff.Config, r.DataDir, runDir)
	if err != nil {
		return fmt.Errorf("not restoring %v: %w", missing, err)
	}
	if err := writeRendered(runDir, rendered); err != nil {
		return fmt.Errorf("not restoring %v: %w", missing, err)
	}
	defer removeRunDir(runDir)

	logger := r.logger()
	var errs []error
	for _, db := range missing {
		logger.Info("Restoring database from backup", "db", db, "destination", eff.Config.Summary(), "source", eff.Source)
		args := append([]string{"restore"}, configArgs(runDir)...)
		args = append(args, "-if-replica-exists", db)
		cmd := exec.Command(path, args...)
		cmd.Env = childEnv(rendered.Env)
		cmd.Stdout, cmd.Stderr = r.Stdout, r.Stderr
		if err := cmd.Run(); err != nil {
			logger.Error("Restore failed; starting with a fresh database", "db", db, "error", err)
			errs = append(errs, fmt.Errorf("restore %s: %w", db, err))
		}
	}
	return errors.Join(errs...)
}

func (r Restorer) logger() *slog.Logger {
	if r.Logger != nil {
		return r.Logger
	}
	return slog.Default()
}
