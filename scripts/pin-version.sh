#!/usr/bin/env bash
set -euo pipefail

version="${1:?usage: pin-version.sh vMAJOR.MINOR.PATCH}"
if [[ ! "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
  echo "version must be a semantic version beginning with v (got: $version)" >&2
  exit 1
fi

files=(README.md docs/index.html deploy/k8s.yaml)
for file in "${files[@]}"; do
  if [[ ! -f "$file" ]]; then
    continue
  fi
  VERSION="$version" perl -0pi -e 's{ghcr\.io/itsmunim/kheya:(?:latest|v?\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?)}{ghcr.io/itsmunim/kheya:$ENV{VERSION}}g' "$file"
  echo "Pinned $file to $version"
done
