#!/bin/bash

# upload-utils.sh
# Shared utilities for Cognitive3D upload scripts
# Source this file with: source ./upload-utils.sh

# Exit immediately if a command exits with a non-zero status.
set -e

# Treat unset variables as an error.
set -u

# ANSI color codes
COLOR_RESET="\033[0m"
COLOR_INFO="\033[1;34m"
COLOR_WARN="\033[1;33m"
COLOR_ERROR="\033[1;31m"
COLOR_DEBUG="\033[0;36m"

# Logging helpers with timestamps. They write to stderr: stdout carries only a script's result.
log_info()  { echo -e "${COLOR_INFO}[$(date '+%Y-%m-%d %H:%M:%S')] [INFO] $1${COLOR_RESET}" >&2; }
log_warn()  { echo -e "${COLOR_WARN}[$(date '+%Y-%m-%d %H:%M:%S')] [WARN] $1${COLOR_RESET}" >&2; }
log_error() { echo -e "${COLOR_ERROR}[$(date '+%Y-%m-%d %H:%M:%S')] [ERROR] $1${COLOR_RESET}" >&2; }
log_debug() { if [ "${VERBOSE:-false}" = true ]; then echo -e "${COLOR_DEBUG}[$(date '+%Y-%m-%d %H:%M:%S')] [DEBUG] $1${COLOR_RESET}" >&2; fi; }

# Backward compatibility alias
log_verbose() { 
  log_debug "$1"
}

# Load environment variables from .env file
load_env_file() {
  local env_file="${1:-.env}"
  
  if [[ -f "$env_file" ]]; then
    log_debug "Loading environment variables from $env_file"
    
    # Read .env file line by line
    while IFS= read -r line; do
      # Skip empty lines and comments
      [[ -z "$line" ]] && continue
      [[ "$line" =~ ^[[:space:]]*# ]] && continue
      
      # Skip lines without '='
      [[ ! "$line" =~ = ]] && continue
      
      # Extract key and value
      key="${line%%=*}"
      value="${line#*=}"
      
      # Trim whitespace
      key=$(echo "$key" | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')
      value=$(echo "$value" | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')

      # Strip surrounding double or single quotes to match the PowerShell
      # Import-C3DEnvironment behavior. Without this, a value like
      # `C3D_DEVELOPER_API_KEY="abc123"` exports the literal `"abc123"`
      # (with quotes) and the resulting Authorization header reads
      # `APIKEY:DEVELOPER "abc123"` — the server returns 401 with the
      # misleading "invalid key" message even though the key is right.
      # See SDK-500.
      if [[ "$value" =~ ^\"(.*)\"$ ]] || [[ "$value" =~ ^\'(.*)\'$ ]]; then
        value="${BASH_REMATCH[1]}"
      fi

      # Skip if key is empty
      [[ -z "$key" ]] && continue
      
      # Validate key format (letters, numbers, underscore only)
      if [[ ! "$key" =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]]; then
        log_debug "Skipping invalid key format: $key"
        continue
      fi
      
      # Only set if not already set (existing env vars take precedence)
      if [[ -z $(printenv "$key" 2>/dev/null) ]]; then
        export "$key"="$value"
        log_debug "Set $key from .env file"
      else
        log_debug "Skipping $key (already set in environment)"
      fi
    done < "$env_file"
    
    log_debug "Finished loading environment variables from $env_file"
  else
    log_debug "No .env file found at $env_file"
  fi
}

# Check for required dependencies
check_dependencies() {
  local missing_deps=()
  
  if ! command -v jq >/dev/null 2>&1; then
    missing_deps+=("jq")
  fi
  
  if ! command -v curl >/dev/null 2>&1; then
    missing_deps+=("curl")
  fi
  
  if [ ${#missing_deps[@]} -gt 0 ]; then
    for dep in "${missing_deps[@]}"; do
      log_error "'$dep' is not installed. Please install it before running this script."
    done
    exit 1
  fi
}

# Validate API key environment variable
# Silent on success — failure-only logging keeps script output clean for piping
# (e.g. `./list-objects.sh ... | jq` shouldn't see diagnostic lines).
validate_api_key() {
  if [[ -z "${C3D_DEVELOPER_API_KEY:-}" ]]; then
    log_error "C3D_DEVELOPER_API_KEY is not set. Please set it with: export C3D_DEVELOPER_API_KEY=your_api_key"
    exit 1
  fi
  log_debug "C3D_DEVELOPER_API_KEY is set."
}

# Get current scene version info from API
# Usage: get_scene_version "$SCENE_ID" "$ENVIRONMENT"
# Returns: Sets SCENE_VERSION_NUMBER and SCENE_VERSION_ID globals
# Return codes: 0 = success, 1 = scene not found or error (non-fatal)
get_scene_version() {
  local scene_id="$1"
  local env="$2"

  local version_url=$(get_api_base_url "$env" "scenes")
  version_url+="/${scene_id}"

  log_debug "Checking current scene version: GET $version_url"

  # --show-error keeps curl quiet on success but surfaces transport-level failures.
  local response=$(curl --silent --show-error --write-out "\n%{http_code}" \
    --header "Authorization: APIKEY:DEVELOPER ${C3D_DEVELOPER_API_KEY}" \
    "$version_url")

  parse_http_response "$response"

  if [[ "$HTTP_STATUS" -eq 200 ]]; then
    # Parse version info from JSON response
    # API returns versions array, get the latest version (last element)
    SCENE_VERSION_NUMBER=$(echo "$HTTP_BODY" | jq -r '.versions[-1].versionNumber // empty')
    SCENE_VERSION_ID=$(echo "$HTTP_BODY" | jq -r '.versions[-1].id // empty')

    if [[ -n "$SCENE_VERSION_NUMBER" ]]; then
      log_info "Current scene version: $SCENE_VERSION_NUMBER (versionId: $SCENE_VERSION_ID)"
    else
      log_debug "Version info not found in response"
    fi
    return 0
  elif [[ "$HTTP_STATUS" -eq 404 ]]; then
    log_debug "Scene not found (HTTP 404) - this is expected for new scene uploads"
    return 1
  else
    log_warn "Could not retrieve scene version (HTTP $HTTP_STATUS) - continuing anyway"
    log_debug "Response: $HTTP_BODY"
    return 1
  fi
}

# Get API base URL based on environment
get_api_base_url() {
  local env="$1"
  local endpoint="${2:-scenes}"  # default to scenes, can be overridden
  
  case "$env" in
    prod)
      echo "https://data.cognitive3d.com/v0/${endpoint}"
      ;;
    dev)
      echo "https://data.c3ddev.com/v0/${endpoint}"
      ;;
    *)
      log_error "Unknown environment: $env"
      exit 1
      ;;
  esac
}

# Validate environment parameter
validate_environment() {
  local env="$1"
  if [[ "$env" != "prod" && "$env" != "dev" ]]; then
    log_error "Invalid environment: $env. Must be 'prod' or 'dev'."
    exit 1
  fi
}

# Validate UUID format
validate_uuid_format() {
  local uuid="$1"
  local field_name="${2:-UUID}"
  
  if [[ ! "$uuid" =~ ^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$ ]]; then
    log_error "Invalid $field_name format: $uuid"
    log_error "Expected UUID format: xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx"
    exit 1
  fi
}

# Parse HTTP response to separate body and status code
parse_http_response() {
  local response="$1"
  
  # Export as global variables for the calling script
  HTTP_BODY=$(echo "$response" | sed '$d')
  HTTP_STATUS=$(echo "$response" | tail -n1)
}

# Handle HTTP errors with specific guidance (using upload-scene.sh patterns).
# Everything it prints, the server's error body included, goes to stderr.
handle_http_error() {
  local status="$1"
  local body="$2"
  local operation="${3:-Upload}"

  log_error "$operation failed with status $status"

  # Check for HTML error pages (server-side errors that return HTML instead of JSON)
  # Unity SDK Reference: ExportUtility.cs:542-547
  if echo "$body" | grep -qi "Internal Server Error\|Bad Request\|<html"; then
    log_error "Server returned an HTML error page instead of API response"
    log_error "This usually indicates a server-side issue. Please try again later."
    echo ""
    log_debug "Raw server response:"
    if [ "${VERBOSE:-false}" = true ]; then
      echo "$body" | head -20
    fi
    exit 1
  fi

  case "$status" in
    401)
      if echo "$body" | grep -i "key expired" >/dev/null 2>&1; then
        log_error "Your developer API key has expired."
        echo ""
        log_warn "To fix this issue:"
        echo "  1. Log into the Cognitive3D dashboard"
        echo "  2. Go to Settings (gear icon) → 'Manage developer key'"
        echo "  3. Generate a new developer API key"
        echo "  4. Update your environment variable: export C3D_DEVELOPER_API_KEY=\"your_new_key\""
        echo ""
        log_info "Once you have a new key, re-run this command."
      else
        log_error "Authentication failed. Please check your developer API key."
        echo ""
        log_warn "Verify your API key is correct:"
        echo "  1. Check the Cognitive3D dashboard: Settings → 'Manage developer key'"
        echo "  2. Ensure you're using the correct environment (--env prod or --env dev)"
        echo "  3. Update your key: export C3D_DEVELOPER_API_KEY=\"your_correct_key\""
      fi
      ;;
    403)
      log_error "Access forbidden. Your API key may not have permission for this operation."
      echo ""
      log_warn "Contact support if you believe this is an error."
      ;;
    404)
      log_error "Resource not found. The ID may be incorrect or the resource may not exist."
      echo ""
      log_warn "Check your IDs and ensure the resource exists in the dashboard."
      ;;
    *)
      log_error "Server response:"
      echo "$body"
      ;;
  esac
  
  exit 1
} >&2

# Log execution time
log_execution_time() {
  local start_time="$1"
  local operation_name="${2:-Operation}"
  local end_time=$(date +%s)
  local duration=$((end_time - start_time))
  
  log_info "$operation_name completed in ${duration} seconds"
}

# Validate file existence and size
validate_file() {
  local file_path="$1"
  local max_size_mb="${2:-100}"  # Default 100MB limit
  local max_file_size=$((max_size_mb * 1024 * 1024))
  
  if [[ ! -f "$file_path" ]]; then
    log_error "Required file missing: $file_path"
    exit 1
  fi
  
  # Check file size
  if command -v stat >/dev/null 2>&1; then
    local file_size
    # Try BSD stat first (macOS), then GNU stat (Linux)
    file_size=$(stat -f%z "$file_path" 2>/dev/null || stat -c%s "$file_path" 2>/dev/null)
    if [[ -n "$file_size" && $file_size -gt $max_file_size ]]; then
      log_error "File too large (>${max_size_mb}MB): $file_path ($(($file_size / 1024 / 1024))MB)"
      exit 1
    fi
    log_debug "File size OK: $(basename "$file_path") ($(($file_size / 1024))KB)"
  else
    log_warn "Cannot check file sizes - 'stat' command not available"
  fi
}

# Resolve the model files for a scene or dynamic object upload.
# Usage: resolve_model_files <directory> <base_name> [any|named]
#   any    exactly one *.glb in the directory (any name), or <base>.gltf + <base>.bin  (scenes)
#   named  <base>.glb, or <base>.gltf + <base>.bin                                     (objects)
# Sets: MODEL_FORMAT ("glb" or "gltf"), MODEL_FILES (paths), MODEL_FORMS (curl --form
# arguments) and MODEL_SUMMARY (the file names). Returns 1 after log_error when the
# directory holds no model, both forms, or more than one .glb — cvr-se-upload rejects
# the same shapes with a 400, so they are caught before anything is sent.
resolve_model_files() {
  local dir="$1" base="$2" mode="${3:-named}"
  local gltf_file="$dir/$base.gltf" bin_file="$dir/$base.bin"
  local glb_files=() separate=() f

  if [[ "$mode" == "any" ]]; then
    for f in "$dir"/*.[gG][lL][bB]; do [[ -f "$f" ]] && glb_files+=("$f"); done
  else
    for f in "$dir/$base".[gG][lL][bB]; do [[ -f "$f" ]] && glb_files+=("$f"); done
  fi
  [[ -f "$gltf_file" ]] && separate+=("$base.gltf")
  [[ -f "$bin_file" ]] && separate+=("$base.bin")

  local glb_count=${#glb_files[@]}
  if (( glb_count > 1 )); then
    local names=""
    for f in "${glb_files[@]}"; do names+="${names:+, }$(basename "$f")"; done
    log_error "Found $glb_count .glb files in $dir ($names). Keep exactly one .glb as the model."
    return 1
  fi
  if (( glb_count == 1 )) && (( ${#separate[@]} > 0 )); then
    local separate_names=""
    for f in "${separate[@]}"; do separate_names+="${separate_names:+, }$f"; done
    log_error "Found $(basename "${glb_files[0]}") alongside ${separate_names} in $dir. Upload either one .glb or $base.gltf + $base.bin, not both."
    return 1
  fi
  if (( glb_count == 1 )); then
    MODEL_FORMAT="glb"
    MODEL_FILES=("${glb_files[0]}")
    MODEL_SUMMARY="$(basename "${glb_files[0]}")"
    # Fixed field name and a quoted path: curl would otherwise split the form
    # argument at the first '=' and the path at ',' or ';' (the gateway reads
    # the filename, not the field name). Quotes and backslashes in the path
    # are escaped for curl's quoting.
    local quoted_path="${glb_files[0]//\\/\\\\}"
    quoted_path="${quoted_path//\"/\\\"}"
    MODEL_FORMS=(--form "file=@\"$quoted_path\"")
    return 0
  fi
  if (( ${#separate[@]} == 0 )); then
    local glb_label="$base.glb"
    [[ "$mode" == "any" ]] && glb_label="one .glb"
    log_error "No model found in $dir: expected $glb_label or $base.gltf + $base.bin"
    return 1
  fi
  if [[ ! -f "$gltf_file" ]]; then
    log_error "Required file missing: $gltf_file (needed with $base.bin)"
    return 1
  fi
  if [[ ! -f "$bin_file" ]]; then
    log_error "Required file missing: $bin_file (needed with $base.gltf)"
    return 1
  fi
  MODEL_FORMAT="gltf"
  MODEL_FILES=("$bin_file" "$gltf_file")
  MODEL_SUMMARY="$base.bin, $base.gltf"
  MODEL_FORMS=(--form "$base.bin=@$bin_file" --form "$base.gltf=@$gltf_file")
}

# The gateway's base name for a dynamic object's converted .bin and images: the
# objectId with every character outside [A-Za-z0-9_-] replaced by '_', at most 64
# characters (glbObjectBaseName in cvr-se-upload). Scenes use the base "scene".
glb_object_base_name() {
  local base
  base=$(printf '%s' "$1" | sed 's/[^A-Za-z0-9_-]/_/g' | cut -c1-64)
  printf '%s' "${base:-object}"
}

# is_reserved_converter_name <filename> <base>
# True when <filename> is <base>_<n>.<ext> (matched in the base's own case): the
# name the gateway gives an image it extracts from a converted .glb, which it
# refuses to receive beside the .glb (HTTP 400).
is_reserved_converter_name() {
  local name="$1" base="$2"
  [[ "$name" == "${base}_"* ]] || return 1
  local rest="${name#"${base}_"}"
  [[ "$rest" =~ ^[0-9]+\.[^.]+$ ]]
}

# Validate directory existence
validate_directory() {
  local dir_path="$1"
  local description="${2:-directory}"
  
  if [[ ! -d "$dir_path" ]]; then
    log_error "The specified $description does not exist: $dir_path"
    exit 1
  fi
}

# Process JSON response with formatting
process_json_response() {
  local response_body="$1"
  local operation_name="${2:-Operation}"
  
  log_info "$operation_name successful. Server response (sanitized):"
  # Try to format JSON response, fall back to raw output
  if echo "$response_body" | jq '.' >/dev/null 2>&1; then
    echo "$response_body" | jq '.'
  else
    echo "$response_body"
  fi
}

# Validate semantic version format
validate_semantic_version() {
  local version="$1"
  local field_name="${2:-version}"

  if [[ ! "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    log_error "Invalid $field_name format: $version"
    log_error "Expected semantic versioning format: x.y.z (e.g., 1.2.3)"
    exit 1
  fi
}

# Upload scene screenshot separately (Unity SDK Reference: EditorCore.cs:2357-2378)
# Usage: upload_screenshot "$SCENE_ID" "$SCREENSHOT_FILE" "$ENVIRONMENT"
# Returns: 0 = success, 1 = failure
upload_screenshot() {
  local scene_id="$1"
  local screenshot_file="$2"
  local env="$3"

  log_info "Uploading scene screenshot separately..."

  # Validate screenshot file exists
  if [[ ! -f "$screenshot_file" ]]; then
    log_error "Screenshot file not found: $screenshot_file"
    return 1
  fi

  # Get current scene version for the screenshot upload
  if ! get_scene_version "$scene_id" "$env"; then
    log_error "Failed to retrieve scene version for screenshot upload"
    return 1
  fi

  if [[ -z "$SCENE_VERSION_NUMBER" ]]; then
    log_error "Scene version number is empty, cannot upload screenshot"
    return 1
  fi

  # Build screenshot upload URL (Unity SDK Reference: CognitiveStatics.cs:66-69)
  # Format: /v0/scenes/{sceneId}/screenshot?version={versionNumber}
  local api_base_url=$(get_api_base_url "$env" "scenes")
  local screenshot_url="${api_base_url}/${scene_id}/screenshot?version=${SCENE_VERSION_NUMBER}"

  log_debug "Screenshot upload URL: $screenshot_url"

  # Upload screenshot using multipart/form-data
  local upload_start_time=$(date +%s)
  local response
  response=$(curl --silent --show-error --write-out "\n%{http_code}" \
    --location "$screenshot_url" \
    --header "Authorization: APIKEY:DEVELOPER ${C3D_DEVELOPER_API_KEY}" \
    --form "screenshot=@$screenshot_file")
  local upload_end_time=$(date +%s)
  local upload_duration=$((upload_end_time - upload_start_time))

  # Parse response
  parse_http_response "$response"

  log_info "Screenshot upload completed in ${upload_duration} seconds (HTTP $HTTP_STATUS)"

  if [[ "$HTTP_STATUS" -ge 200 && "$HTTP_STATUS" -lt 300 ]]; then
    log_info "✓ Screenshot uploaded successfully"
    return 0
  else
    log_warn "Screenshot upload failed with status $HTTP_STATUS"
    log_debug "Response: $HTTP_BODY"
    return 1
  fi
}