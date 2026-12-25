#!/usr/bin/env bash
# Fails when identifiers of private systems appear in the tree. The bracket classes keep this file from matching itself.
set -euo pipefail
cd "$(dirname "$0")/.."
pattern='workers[.]dev|pages[.]dev|Apple[C]oach|database[_]id|business[-]docs|E[N]ISA|Ley de [S]ociedades|TOPOLOGICAL[_]RING'
if grep -rnE --exclude-dir=.git --exclude-dir=bin "$pattern" .; then
  echo "private identifiers found" >&2
  exit 1
fi
echo "no private identifiers"
