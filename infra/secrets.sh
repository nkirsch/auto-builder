#!/usr/bin/env bash
# Combined secrets (internal/secretenv): one Secret Manager secret holds a JSON
# object of env names to values, mounted as env SECRETS or SECRETS_<NAME>.
#
# By hand, set one value (read from stdin) or list a secret's keys:
#   infra/secrets.sh PROJECT SECRET KEY < value
#   infra/secrets.sh PROJECT SECRET
# A running service reads the new value from its next revision.
#
# Sourced by the setup scripts for blob(); it uses $PROJECT.

_g() { gcloud --project "$PROJECT" --quiet --verbosity error "$@"; }

# blob SECRET KEY=VALUE|KEY:=VALUE...: create SECRET or update it; KEY=VALUE adds
# a key it lacks, KEY:=VALUE sets it. On a change it adds a version and destroys
# the ones before, so only one is billed.
blob() {
  local name=$1 cur new old v; shift
  cur=$(_g secrets versions access latest --secret "$name" 2>/dev/null) || cur=
  new=$(printf '%s\0' "$cur" "$@" | python3 -c '
import json, sys
cur, *pairs = sys.stdin.read().split("\0")[:-1]
d = json.loads(cur) if cur else {}
before = dict(d)
for p in pairs:
    k, _, v = p.partition("=")
    if k.endswith(":"):
        d[k[:-1]] = v
    else:
        d.setdefault(k, v)
if not cur or d != before:
    print(json.dumps(d, sort_keys=True))')
  [ -n "$new" ] || return 0
  if _g secrets describe "$name" >/dev/null 2>&1; then
    old=$(_g secrets versions list "$name" \
      --filter 'state=ENABLED OR state=DISABLED' --format 'value(name.basename())')
    printf '%s' "$new" | _g secrets versions add "$name" --data-file - >/dev/null
    for v in $old; do
      _g secrets versions destroy "$v" --secret "$name" >/dev/null
    done
  else
    printf '%s' "$new" | _g secrets create "$name" \
      --replication-policy automatic --data-file - >/dev/null
  fi
}

# blob_get SECRET KEY: print one value.
blob_get() {
  _g secrets versions access latest --secret "$1" |
    python3 -c 'import json, sys; print(json.load(sys.stdin)[sys.argv[1]], end="")' "$2"
}

if [ "${BASH_SOURCE[0]}" = "$0" ]; then
  set -euo pipefail
  [ $# -ge 2 ] || { sed -n '5,7p' "$0" >&2; exit 2; }
  PROJECT=$1
  if [ $# -eq 2 ]; then
    _g secrets versions access latest --secret "$2" |
      python3 -c 'import json, sys; print("\n".join(sorted(json.load(sys.stdin))))'
  else
    blob "$2" "$3:=$(cat)"
  fi
fi
