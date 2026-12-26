#!/bin/bash

# test-output-streams.sh
#
# Offline tests of what each legacy script writes to stdout and to stderr:
# stdout carries only the result, stderr carries the logs and curl's own
# diagnostic when a request fails before an HTTP response arrives.
#
# A fake curl on PATH answers every request with a canned response. Requests
# picked by FAKE_CURL_REFUSE go to the real curl through a closed local port,
# so they fail to connect and never leave this machine.

set -euo pipefail

cd "$(dirname "$0")/.."
REPO="$PWD"

source ./test-scripts/test-utils.sh

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
mkdir -p "$WORK/bin" "$WORK/run" "$WORK/scene" "$WORK/object"

SCENE_ID="11111111-2222-3333-4444-555555555555"
FAKE_KEY="fake-key-for-stream-tests"
REAL_CURL=$(command -v curl)

cat > "$WORK/bin/curl" <<'FAKE'
#!/bin/bash
kind=get
url=""
for arg in "$@"; do
  case "$arg" in
    screenshot=@*) kind=screenshot ;;
    --form|--data-binary) [[ "$kind" == screenshot ]] || kind=upload ;;
    https://*) url="$arg" ;;
  esac
done

if [[ "${FAKE_CURL_REFUSE:-}" == "$kind" ]]; then
  exec "$REAL_CURL" -q --noproxy "" --proxy http://127.0.0.1:1 "$@"
fi

if [[ -n "${FAKE_CURL_STATUS:-}" ]]; then
  printf '%s\n%s' "${FAKE_CURL_BODY:-}" "$FAKE_CURL_STATUS"
  exit 0
fi

case "$kind:$url" in
  get:*/objects) printf '[{"sdkId":"cube-id","meshName":"cube","name":"cube"}]\n200' ;;
  get:*) printf '{"versions":[{"versionNumber":3,"id":42}]}\n200' ;;
  screenshot:*) printf '\n200' ;;
  upload:*/scenes) printf '"%s"\n201' "$FAKE_CURL_SCENE_ID" ;;
  upload:*/scenes/*) printf '\n200' ;;
  upload:*) printf '{"accepted":true}\n200' ;;
esac
FAKE
chmod +x "$WORK/bin/curl"

printf 'x' > "$WORK/scene/scene.glb"
printf 'x' > "$WORK/scene/screenshot.png"
printf 'x' > "$WORK/object/cube.glb"
printf 'x' > "$WORK/object/cvr_object_thumbnail.png"

# run <VAR=value>... -- <script> <args>...: sets OUT, ERR and STATUS. Runs in a
# scratch directory, so no .env file is loaded and generated files stay out of the repo.
run() {
  local settings=()
  while [[ "$1" != "--" ]]; do settings+=("$1"); shift; done
  shift
  local script="$1"
  shift
  STATUS=0
  (
    cd "$WORK/run"
    env -u C3D_SCENE_ID -u C3D_ENV -u C3D_DEFAULT_ENVIRONMENT \
      PATH="$WORK/bin:$PATH" REAL_CURL="$REAL_CURL" FAKE_CURL_SCENE_ID="$SCENE_ID" \
      C3D_DEVELOPER_API_KEY="$FAKE_KEY" ${settings[@]+"${settings[@]}"} \
      "$REPO/$script" "$@"
  ) > "$WORK/out" 2> "$WORK/err" || STATUS=$?
  OUT=$(cat "$WORK/out")
  ERR=$(cat "$WORK/err")
  if [[ "$OUT$ERR" == *"$FAKE_KEY"* ]]; then
    print_fail "$script printed the API key"
  fi
}

# check <label> <condition result>: records one pass or fail, with both streams on failure
check() {
  print_test "$TESTS_TOTAL" "$1"
  if [[ "$2" == 0 ]]; then
    print_pass "$1"
  else
    print_fail "$1 — exit $STATUS, stdout [$OUT], stderr [$ERR]"
  fi
}

is_clean() { [[ "$OUT" != *"[INFO]"* && "$OUT" != *"[WARN]"* && "$OUT" != *"[ERROR]"* && "$OUT" != *"[DEBUG]"* && "$OUT" != *$'\033'* ]]; }

print_section "RESULT ON STDOUT, LOGS ON STDERR"

run -- list-objects.sh --scene_id "$SCENE_ID" --env dev --verbose
R=1; [[ $STATUS == 0 && "$(jq -r '.[0].sdkId' "$WORK/out" 2>/dev/null)" == cube-id && "$ERR" == *"[DEBUG]"* ]] && R=0
check "list-objects: stdout is only the JSON, verbose logs on stderr" "$R"

run -- upload-scene.sh --scene_dir "$WORK/scene" --scene_name Test --env dev --verbose
R=1; [[ $STATUS == 0 && "$OUT" == "$SCENE_ID" && "$ERR" == *"Screenshot uploaded successfully"* ]] && R=0
check "upload-scene: stdout is only the new scene id" "$R"

run -- upload-scene.sh --scene_dir "$WORK/scene" --scene_id "$SCENE_ID" --env dev --verbose
R=1; [[ $STATUS == 0 && ! -s "$WORK/out" && "$ERR" == *"Scene updated successfully"* ]] && R=0
check "upload-scene: an update prints nothing on stdout" "$R"

run -- upload-object.sh --scene_id "$SCENE_ID" --object_filename cube --object_dir "$WORK/object" --env dev --verbose
R=1; [[ $STATUS == 0 && "$(jq -r .accepted "$WORK/out" 2>/dev/null)" == true && "$ERR" == *"Manifest updated"* ]] && R=0
check "upload-object: stdout is only the response JSON" "$R"

run -- upload-object-manifest.sh --scene_id "$SCENE_ID" --env dev --verbose
R=1; [[ $STATUS == 0 && "$(jq -r .accepted "$WORK/out" 2>/dev/null)" == true && "$ERR" == *"[INFO]"* ]] && R=0
check "upload-object-manifest: stdout is only the response JSON" "$R"

print_section "DRY RUN PREVIEW STAYS ON STDOUT"

run -- upload-scene.sh --scene_dir "$WORK/scene" --scene_id "$SCENE_ID" --env dev --dry_run
R=1; is_clean && [[ $STATUS == 0 && "$OUT" == *"curl --silent --show-error"*"[REDACTED]"* && "$ERR" == *"DRY RUN completed"* ]] && R=0
check "upload-scene: dry run" "$R"

run -- upload-object.sh --scene_id "$SCENE_ID" --object_filename cube --object_dir "$WORK/object" --env dev --dry_run
R=1; is_clean && [[ $STATUS == 0 && "$OUT" == "curl --silent --show-error"*REDACTED* && "$ERR" == *"DRY RUN completed"* ]] && R=0
check "upload-object: dry run" "$R"

run -- upload-object-manifest.sh --scene_id "$SCENE_ID" --env dev --dry_run
R=1; is_clean && [[ $STATUS == 0 && "$OUT" == "curl --silent --show-error"*"[REDACTED]"* && "$ERR" == *"DRY RUN completed"* ]] && R=0
check "upload-object-manifest: dry run" "$R"

print_section "FAILURES LEAVE STDOUT EMPTY"

run FAKE_CURL_STATUS=401 FAKE_CURL_BODY="key expired" -- list-objects.sh --scene_id "$SCENE_ID" --env dev
R=1; [[ $STATUS == 1 && ! -s "$WORK/out" && "$ERR" == *"Generate a new developer API key"* ]] && R=0
check "list-objects: the steps to fix an expired key are on stderr" "$R"

run FAKE_CURL_STATUS=500 FAKE_CURL_BODY="gateway detail" -- list-objects.sh --scene_id "$SCENE_ID" --env dev
R=1; [[ $STATUS == 1 && ! -s "$WORK/out" && "$ERR" == *"gateway detail"* ]] && R=0
check "list-objects: the server's error body is on stderr" "$R"

run -- list-objects.sh
R=1; [[ $STATUS == 1 && ! -s "$WORK/out" && "$ERR" == *"Usage:"* ]] && R=0
check "list-objects: usage after a missing argument is on stderr" "$R"

print_section "TRANSPORT FAILURES SHOW CURL'S DIAGNOSTIC"

# assert_curl_error <label> <expected exit: zero|nonzero>
assert_curl_error() {
  local result=1
  if [[ "$ERR" == *"curl: ("* ]] && is_clean; then
    if [[ "$2" == zero && $STATUS == 0 ]] || [[ "$2" == nonzero && $STATUS != 0 ]]; then result=0; fi
  fi
  check "$1" "$result"
}

run FAKE_CURL_REFUSE=get -- list-objects.sh --scene_id "$SCENE_ID" --env dev
assert_curl_error "list-objects: scene request" nonzero

run FAKE_CURL_REFUSE=get -- upload-object.sh --scene_id "$SCENE_ID" --object_filename cube --object_dir "$WORK/object" --env dev
assert_curl_error "upload-object: version request" nonzero

run FAKE_CURL_REFUSE=upload -- upload-object.sh --scene_id "$SCENE_ID" --object_filename cube --object_dir "$WORK/object" --env dev
assert_curl_error "upload-object: upload" nonzero

run FAKE_CURL_REFUSE=upload -- upload-object-manifest.sh --scene_id "$SCENE_ID" --env dev
assert_curl_error "upload-object-manifest: upload" nonzero

run FAKE_CURL_REFUSE=upload -- upload-scene.sh --scene_dir "$WORK/scene" --scene_name Test --env dev
assert_curl_error "upload-scene: upload" nonzero

# A failed screenshot request is only a warning once the scene itself is uploaded.
run FAKE_CURL_REFUSE=screenshot -- upload-scene.sh --scene_dir "$WORK/scene" --scene_name Test --env dev
assert_curl_error "upload-scene: separate screenshot request" zero
R=1; [[ "$OUT" == "$SCENE_ID" ]] && R=0
check "upload-scene: the scene id survives a failed screenshot request" "$R"

print_summary
