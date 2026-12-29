#!/bin/sh
# Keep the four-second seed counts fixed when extending the window.
set -eu

mixed() {
    go run ./bench/mongo-contention -mode mixed -seconds 30 -workers 4 \
        -ingesters 32 -rate "$1" -backlog "$2" -max-pool "$3"
}

mixed 80 320 24
for rate in 400 1200
do
    mixed "$rate" "$((4 * rate))" 24
    mixed "$rate" 0 24
    mixed "$rate" "$((4 * rate))" 4
done
