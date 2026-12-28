#!/bin/sh
set -eu
umask 077
test "$#" = 1
key=$(cat "${DOOV_KEY_FILE:-/run/doov-model.key}")
test -n "$key"
home=$(mktemp -d /tmp/doov.XXXXXXXX)
trap 'rm -rf "$home"' EXIT
cd "$home"
export HOME="$home" OPENAI_API_KEY="$key"
export OPENCODE_DISABLE_AUTOUPDATE=1 OPENCODE_DISABLE_MODELS_FETCH=1
export OPENCODE_DISABLE_PROJECT_CONFIG=1 OPENCODE_DISABLE_CLAUDE_CODE=1
export OPENCODE_CONFIG_CONTENT='{"permissions":[
 {"action":"*","resource":"*","effect":"deny"},
 {"action":"read","resource":"*","effect":"allow"},
 {"action":"read","resource":"/run/*","effect":"deny"},
 {"action":"read","resource":"/proc/*","effect":"deny"},
 {"action":"read","resource":"/dev/*","effect":"deny"},
 {"action":"external_directory","resource":"/src/*","effect":"allow"},
 {"action":"external_directory","resource":"/base/*","effect":"allow"}
]}'
cat >task.txt
test -s task.txt
opencode --standalone run --model "$1" --archived --format json --file task.txt \
  'Read task.txt and return only the requested JSON.' </dev/null
