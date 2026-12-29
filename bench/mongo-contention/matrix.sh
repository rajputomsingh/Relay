#!/bin/sh
# From the repo root. stdout is JSON Lines, diagnostics go to stderr.
set -eu

for rate in 80 400 1200
do
    trial() {
        go run ./bench/mongo-contention -rate "$rate" -ingesters 32 -seconds 4 -repeat 3 "$@"
    }
    trial -max-pool 24 -workers 4
    trial -max-pool 4 -workers 4 -mode mixed
    trial -max-pool 24 -workers 1 -mode mixed
    trial -max-pool 24 -workers 4 -mode mixed -backlog 0
done
