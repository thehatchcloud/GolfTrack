package backup

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests run the Supervisor and Restorer against a fake `litestream`: a
// shell script that appends one line per call to a log (its pid, arguments
// and the environment variables that matter), and behaves according to the
// mode baked into it:
//
//	""          replicate runs until SIGTERM; restore creates the database
//	"crash"     replicate exits 1 straight away
//	"stubborn"  replicate ignores SIGTERM (only SIGKILL ends it)
//	"fail"      restore exits 3
//
// A real Litestream and a real bucket are owner checks (see #174).

type fakeLitestream struct {
	bin, log string
}

func newFakeLitestream(t *testing.T, mode string) fakeLitestream {
	t.Helper()
	dir := t.TempDir()
	f := fakeLitestream{bin: filepath.Join(dir, "litestream"), log: filepath.Join(dir, "calls.log")}
	script := `#!/bin/sh
log='` + f.log + `'
mode='` + mode + `'
echo "pid=$$ args=$* gac=${GOOGLE_APPLICATION_CREDENTIALS:-} key=${` + EnvSecretsKey + `:-unset}" >> "$log"
case "$1" in
restore)
  for db; do :; done
  [ "$mode" = fail ] && exit 3
  : > "$db"
  exit 0;;
replicate)
  case "$mode" in
  crash) exit 1;;
  stubborn) trap 'echo "pid=$$ term-ignored" >> "$log"' TERM;;
  *) trap 'echo "pid=$$ term" >> "$log"; exit 0' TERM;;
  esac
  while :; do sleep 0.02; done;;
esac
`
	if err := os.WriteFile(f.bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return f
}

// lines returns the log's lines.
func (f fakeLitestream) lines(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(f.log)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// count is how many log lines contain all of subs.
func (f fakeLitestream) count(t *testing.T, subs ...string) int {
	n := 0
	for _, l := range f.lines(t) {
		ok := true
		for _, s := range subs {
			ok = ok && strings.Contains(l, s)
		}
		if ok {
			n++
		}
	}
	return n
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func fileDest(t *testing.T) Effective {
	return Effective{
		Config: Config{Kind: KindFile, File: &FileConfig{Path: t.TempDir()}},
		Source: SourceUI,
	}
}

func newTestSupervisor(t *testing.T, f fakeLitestream) *Supervisor {
	t.Helper()
	s := &Supervisor{
		Binary:      f.bin,
		DataDir:     t.TempDir(),
		StopTimeout: 2 * time.Second,
		MinBackoff:  10 * time.Millisecond,
		MaxBackoff:  40 * time.Millisecond,
	}
	t.Cleanup(s.Shutdown)
	return s
}

// ---- Supervisor ----

func TestSupervisorStartApplyStop(t *testing.T) {
	clearEnv(t)
	t.Setenv(EnvSecretsKey, "must-not-reach-litestream")
	f := newFakeLitestream(t, "")
	s := newTestSupervisor(t, f)
	runDir := RunDir(s.DataDir)
	cfgPath := filepath.Join(runDir, RenderedConfigFile)

	first := fileDest(t)
	if err := s.Apply(first); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	waitFor(t, "replicate to start", func() bool { return f.count(t, "args=replicate") == 1 })

	wantArgs := "args=replicate -config " + cfgPath + " -no-expand-env"
	if f.count(t, wantArgs) != 1 {
		t.Errorf("replicate args: got %q, want a line containing %q", f.lines(t), wantArgs)
	}
	if f.count(t, "key=unset") != 1 {
		t.Errorf("%s was passed to litestream: %q", EnvSecretsKey, f.lines(t))
	}
	st := s.Status()
	if !st.Running || st.Source != SourceUI || st.Destination != first.Config.Summary() || st.StartedAt.IsZero() || st.LastError != "" {
		t.Errorf("status after start: %+v", st)
	}
	assertPrivateFile(t, cfgPath)
	cfg, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(cfg), first.Config.File.Path) {
		t.Errorf("rendered config does not name the destination:\n%s", cfg)
	}

	// A new setting: the old Litestream gets SIGTERM and has exited before
	// the new one starts, so two never run at once.
	second := fileDest(t)
	if err := s.Apply(second); err != nil {
		t.Fatalf("second Apply: %v", err)
	}
	waitFor(t, "second replicate to start", func() bool { return f.count(t, "args=replicate") == 2 })
	lines := f.lines(t)
	if len(lines) != 3 || !strings.Contains(lines[1], "term") || !strings.Contains(lines[2], "args=replicate") {
		t.Errorf("want start, term, start; got %q", lines)
	}
	cfg, _ = os.ReadFile(cfgPath)
	if !strings.Contains(string(cfg), second.Config.File.Path) || strings.Contains(string(cfg), first.Config.File.Path) {
		t.Errorf("rendered config is not the new destination's:\n%s", cfg)
	}

	// Off: Litestream stops and the rendered files go.
	if err := s.Apply(Effective{Config: Config{Kind: KindNone}, Source: SourceUI}); err != nil {
		t.Fatalf("Apply(none): %v", err)
	}
	if n := f.count(t, "term"); n != 2 {
		t.Errorf("want 2 SIGTERMs after turning backups off, got %d: %q", n, f.lines(t))
	}
	if st := s.Status(); st.Running {
		t.Errorf("still running after Apply(none): %+v", st)
	}
	assertGone(t, runDir)
}

func TestSupervisorShutdownRemovesPlaintextFiles(t *testing.T) {
	clearEnv(t)
	f := newFakeLitestream(t, "")
	s := newTestSupervisor(t, f)

	key, _ := sshKeys(t)
	eff := Effective{Source: SourceUI, Config: Config{Kind: KindSFTP, SFTP: &SFTPConfig{
		Host: "backup.example.com", User: "golftrack", Path: "/srv/backup", PrivateKey: key,
	}}}
	if err := s.Apply(eff); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	waitFor(t, "replicate to start", func() bool { return f.count(t, "args=replicate") == 1 })
	assertPrivateFile(t, filepath.Join(RunDir(s.DataDir), sftpKeyFile))
	if fi, err := os.Stat(RunDir(s.DataDir)); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("runtime directory mode: %v, %v", fi, err)
	}

	s.Shutdown()
	if f.count(t, "term") != 1 {
		t.Errorf("Shutdown did not SIGTERM litestream: %q", f.lines(t))
	}
	if s.Status().Running {
		t.Error("still running after Shutdown")
	}
	assertGone(t, RunDir(s.DataDir))
}

func TestSupervisorRestartsAfterCrashWithBackoff(t *testing.T) {
	clearEnv(t)
	f := newFakeLitestream(t, "crash")
	s := newTestSupervisor(t, f)

	if err := s.Apply(fileDest(t)); err != nil {
		t.Fatalf("Apply: %v", err) // the first start itself succeeds
	}
	waitFor(t, "three restarts", func() bool { return s.Status().Restarts >= 3 })
	st := s.Status()
	if !strings.Contains(st.LastError, "stopped unexpectedly") || st.LastErrorAt.IsZero() {
		t.Errorf("crash not recorded in status: %+v", st)
	}

	s.Shutdown()
	n := f.count(t, "args=replicate")
	time.Sleep(100 * time.Millisecond) // > MaxBackoff
	if f.count(t, "args=replicate") != n {
		t.Error("litestream was started again after Shutdown")
	}

	// Applying again clears the old run's history.
	g := newFakeLitestream(t, "")
	s.Binary = g.bin
	if err := s.Apply(fileDest(t)); err != nil {
		t.Fatal(err)
	}
	if st := s.Status(); st.Restarts != 0 || st.LastError != "" {
		t.Errorf("status not reset by Apply: %+v", st)
	}
}

func TestSupervisorKillsLitestreamThatIgnoresSIGTERM(t *testing.T) {
	clearEnv(t)
	f := newFakeLitestream(t, "stubborn")
	s := newTestSupervisor(t, f)
	s.StopTimeout = 200 * time.Millisecond

	if err := s.Apply(fileDest(t)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "replicate to start", func() bool { return f.count(t, "args=replicate") == 1 })

	begun := time.Now()
	s.Shutdown()
	if took := time.Since(begun); took < s.StopTimeout || took > 3*time.Second {
		t.Errorf("Shutdown took %v; want just over StopTimeout (%v)", took, s.StopTimeout)
	}
	if f.count(t, "term-ignored") != 1 {
		t.Errorf("SIGTERM was not sent first: %q", f.lines(t))
	}
	assertGone(t, RunDir(s.DataDir))
}

func TestSupervisorPassesGCSCredentialsFile(t *testing.T) {
	clearEnv(t)
	f := newFakeLitestream(t, "")
	s := newTestSupervisor(t, f)

	eff := Effective{Source: SourceUI, Config: Config{Kind: KindGCS, GCS: &GCSConfig{
		Bucket: "golftrack", Path: "pocketbase", ServiceAccountJSON: serviceAccountJSON,
	}}}
	if err := s.Apply(eff); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "replicate to start", func() bool { return f.count(t, "args=replicate") == 1 })

	cred := filepath.Join(RunDir(s.DataDir), gcsCredentialsFile)
	if f.count(t, "gac="+cred) != 1 {
		t.Errorf("GOOGLE_APPLICATION_CREDENTIALS not set to %s: %q", cred, f.lines(t))
	}
	assertPrivateFile(t, cred)
	if data, _ := os.ReadFile(cred); string(data) != serviceAccountJSON {
		t.Errorf("credentials file: %q", data)
	}
}

func TestSupervisorDoesNotStart(t *testing.T) {
	clearEnv(t)

	t.Run("credentials can't be decrypted", func(t *testing.T) {
		f := newFakeLitestream(t, "")
		s := newTestSupervisor(t, f)
		eff := fileDest(t)
		eff.NeedsCredentials = true
		if err := s.Apply(eff); !errors.Is(err, ErrNeedsCredentials) {
			t.Fatalf("Apply: %v, want ErrNeedsCredentials", err)
		}
		if st := s.Status(); st.Running || !st.NeedsCredentials || st.LastError == "" {
			t.Errorf("status: %+v", st)
		}
		if len(f.lines(t)) != 0 {
			t.Errorf("litestream ran: %q", f.lines(t))
		}
	})

	t.Run("litestream missing", func(t *testing.T) {
		s := newTestSupervisor(t, fakeLitestream{bin: filepath.Join(t.TempDir(), "no-such-litestream")})
		if err := s.Apply(fileDest(t)); err == nil {
			t.Fatal("Apply succeeded without a litestream binary")
		}
		if st := s.Status(); st.Running || !strings.Contains(st.LastError, "litestream not found") {
			t.Errorf("status: %+v", st)
		}
		assertGone(t, RunDir(s.DataDir))
	})
}

// ---- Restore on boot ----

func TestRestoreMissingOnlyRestoresMissingDatabases(t *testing.T) {
	clearEnv(t)
	t.Setenv(EnvSecretsKey, "must-not-reach-litestream")
	f := newFakeLitestream(t, "")
	dataDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dataDir, "data.db"), []byte("existing"), 0o644); err != nil {
		t.Fatal(err)
	}

	r := Restorer{Binary: f.bin, DataDir: dataDir}
	if err := r.RestoreMissing(fileDest(t)); err != nil {
		t.Fatalf("RestoreMissing: %v", err)
	}
	cfgPath := filepath.Join(RunDir(dataDir), RenderedConfigFile)
	want := "args=restore -config " + cfgPath + " -no-expand-env -if-replica-exists " + filepath.Join(dataDir, "auxiliary.db")
	if lines := f.lines(t); len(lines) != 1 || !strings.Contains(lines[0], want) || !strings.Contains(lines[0], "key=unset") {
		t.Errorf("want one call containing %q (and no secrets key); got %q", want, lines)
	}
	if data, _ := os.ReadFile(filepath.Join(dataDir, "data.db")); string(data) != "existing" {
		t.Error("an existing database was touched")
	}
	assertGone(t, RunDir(dataDir))

	// Both present now: nothing to do.
	if err := r.RestoreMissing(fileDest(t)); err != nil {
		t.Fatal(err)
	}
	if n := len(f.lines(t)); n != 1 {
		t.Errorf("litestream called with nothing missing: %q", f.lines(t))
	}
}

func TestRestoreMissingUsesSavedSettingOverEnv(t *testing.T) {
	clearEnv(t)
	t.Setenv(EnvBucket, "env-bucket")
	f := newFakeLitestream(t, "")
	dataDir := t.TempDir()

	store := &Store{Dir: filepath.Join(dataDir, DirName)}
	saved := fileDest(t).Config
	if err := store.Save(saved); err != nil {
		t.Fatal(err)
	}
	eff, err := store.Effective()
	if err != nil {
		t.Fatal(err)
	}

	// Capture the config Litestream was given, before it is removed.
	f2 := fakeLitestream{bin: f.bin + "-copy", log: f.log}
	script, _ := os.ReadFile(f.bin)
	copyCfg := strings.Replace(string(script), "restore)\n", "restore)\n  cat \"$3\" > '"+f.log+".cfg'\n", 1)
	if err := os.WriteFile(f2.bin, []byte(copyCfg), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := (Restorer{Binary: f2.bin, DataDir: dataDir}).RestoreMissing(eff); err != nil {
		t.Fatal(err)
	}
	if n := f2.count(t, "args=restore"); n != 2 {
		t.Fatalf("want 2 restores, got %q", f2.lines(t))
	}
	cfg, err := os.ReadFile(f.log + ".cfg")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cfg), saved.File.Path) || strings.Contains(string(cfg), "env-bucket") {
		t.Errorf("restore did not use the saved setting:\n%s", cfg)
	}
	// The saved setting itself is kept.
	if _, err := os.Stat(filepath.Join(store.Dir, configFile)); err != nil {
		t.Errorf("saved setting removed: %v", err)
	}
}

func TestRestoreMissingSkips(t *testing.T) {
	clearEnv(t)

	t.Run("backups off", func(t *testing.T) {
		f := newFakeLitestream(t, "")
		r := Restorer{Binary: f.bin, DataDir: t.TempDir()}
		if err := r.RestoreMissing(Effective{Config: Config{Kind: KindNone}, Source: SourceNone}); err != nil {
			t.Fatal(err)
		}
		if len(f.lines(t)) != 0 {
			t.Errorf("litestream ran: %q", f.lines(t))
		}
	})

	t.Run("credentials can't be decrypted", func(t *testing.T) {
		f := newFakeLitestream(t, "")
		r := Restorer{Binary: f.bin, DataDir: t.TempDir()}
		eff := fileDest(t)
		eff.NeedsCredentials = true
		err := r.RestoreMissing(eff)
		if err == nil || !strings.Contains(err.Error(), EnvSecretsKey) {
			t.Fatalf("want an error naming %s, got %v", EnvSecretsKey, err)
		}
		if len(f.lines(t)) != 0 {
			t.Errorf("litestream ran: %q", f.lines(t))
		}
	})
}

func TestRestoreMissingFailureIsReportedAndContinues(t *testing.T) {
	clearEnv(t)
	f := newFakeLitestream(t, "fail")
	dataDir := t.TempDir()

	err := (Restorer{Binary: f.bin, DataDir: dataDir}).RestoreMissing(fileDest(t))
	if err == nil {
		t.Fatal("want an error from a failed restore")
	}
	if n := f.count(t, "args=restore"); n != 2 {
		t.Errorf("want both databases tried, got %q", f.lines(t))
	}
	assertGone(t, RunDir(dataDir))
}

// ---- helpers ----

func assertPrivateFile(t *testing.T, path string) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("%s mode %v, want 0600", path, fi.Mode().Perm())
	}
}

func assertGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s still exists (err %v)", path, err)
	}
}
