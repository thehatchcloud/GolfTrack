package backup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// RunDirName is the folder, inside Dir, that holds the rendered Litestream
// config, any credential files it points at, and Litestream's control
// socket. It exists only while Litestream runs: the files hold decrypted
// credentials, so they are removed as soon as the process stops.
const RunDirName = "run"

// DefaultBinary is the Litestream executable, looked up on PATH. The
// Dockerfile installs it at /usr/local/bin/litestream.
const DefaultBinary = "litestream"

// RunDir is the runtime directory for a PocketBase data directory.
func RunDir(dataDir string) string {
	return filepath.Join(dataDir, DirName, RunDirName)
}

// SocketPath is Litestream's control socket for a PocketBase data directory,
// for the status endpoint (#175) to query.
func SocketPath(dataDir string) string {
	return filepath.Join(RunDir(dataDir), SocketFile)
}

// configArgs are the flags every Litestream command gets: the rendered
// config, read literally. -no-expand-env stops Litestream from reading a "$"
// in a password as an environment variable (see Render).
func configArgs(runDir string) []string {
	return []string{"-config", filepath.Join(runDir, RenderedConfigFile), "-no-expand-env"}
}

// writeRendered replaces the runtime directory's contents with r's files,
// each mode 0600 in a 0700 directory. Starting from an empty directory means
// no credential file from an earlier destination (an SFTP key after a switch
// to S3, say) is left behind.
func writeRendered(runDir string, r Rendered) error {
	if err := removeRunDir(runDir); err != nil {
		return err
	}
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", runDir, err)
	}
	// MkdirAll leaves an existing parent's mode alone; the backup folder
	// holds the saved setting too, so keep it private either way.
	if err := os.Chmod(filepath.Dir(runDir), 0o700); err != nil {
		return err
	}
	for name, data := range r.Files {
		if err := writeFileAtomic(filepath.Join(runDir, name), data); err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}
	}
	return nil
}

// removeRunDir deletes the runtime directory and the plaintext credentials
// in it.
func removeRunDir(runDir string) error {
	if err := os.RemoveAll(runDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", runDir, err)
	}
	return nil
}

// childEnv is the environment for a Litestream process: the app's own, minus
// the key that decrypts stored credentials (Litestream never needs it), plus
// what Render asked for.
func childEnv(extra []string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, EnvSecretsKey+"=") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, extra...)
}
