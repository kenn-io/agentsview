# Select the build cache, if the group holds it. Module caches keep everything,
# and golangci-lint itself deletes results that no run has used for five days.
# Its results must stay longer than one run: when nothing changed, a run reads
# few of them, but the next edit needs the others.
paths=()
build="$(go env GOCACHE)"
while IFS= read -r path; do
  path="${path/#\~/$HOME}"
  if [ "$path" != "$build" ]; then continue; fi
  if [ "$RUNNER_OS" = 'Windows' ]; then path="$(cygpath -u "$path")"; fi
  if [ -d "$path" ]; then paths+=("$path"); fi
done <<< "$GO_CACHE_PATHS"
