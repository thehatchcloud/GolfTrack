#!/bin/sh
set -e

# golftrack-pb owns everything that happens at startup (#174):
#
#   - it reconciles the database to the embedded schema (main.go / schema.go);
#   - it restores data.db / auxiliary.db from the backup destination when they
#     are missing, before opening them;
#   - it starts `litestream replicate` as its own child process, and restarts
#     it with a new config when an administrator changes the backup setting.
#
# The backup destination is the setting saved on the backup settings page,
# or — when nothing has been saved — the LITESTREAM_* variables (see
# internal/backup and DEPLOYMENT.md). With neither, nothing is replicated.
#
# So there is exactly one process to run. Keep it an `exec`, so golftrack-pb
# is PID 1 and receives the container's SIGTERM directly: it shuts the HTTP
# server down, then stops Litestream after its final sync.
exec ./golftrack-pb serve --http=0.0.0.0:8090 --dir /data
