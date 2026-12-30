#!/bin/sh
set +x
set -eu
umask 077
export LC_ALL=C
unset OPENAI_API_KEY OPENCODE_API_KEY DEEPSEEK_API_KEY key
test "$#" = 1
valid_part() {
  case "$1" in
    ''|[!a-zA-Z0-9]*|*[!a-zA-Z0-9_.-]*) exit 1 ;;
  esac
}
case "$1" in
  openai/*'#'*|opencode-go/*) ;;
  *) exit 1 ;;
esac
model=${1#*/}
valid_part "${model%%#*}"
case "$model" in
  *'#'*) valid_part "${model#*#}" ;;
esac

IFS= read -r key
case "$key" in
  ''|*[![:graph:]]*) exit 1 ;;
esac
test "${#key}" -le 16384
home=$(mktemp -d /tmp/doov.XXXXXXXX)
trap 'unset OPENAI_API_KEY OPENCODE_API_KEY; rm -rf "$home"' EXIT
cd "$home"
export HOME="$home"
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
case "$1" in
  openai/*) export OPENAI_API_KEY="$key" ;;
  opencode-go/*) export OPENCODE_API_KEY="$key" ;;
esac
unset key
opencode --standalone run --model "$1" --archived --format json --file task.txt \
  'Read task.txt and return only the requested JSON.' </dev/null 2>/dev/null
