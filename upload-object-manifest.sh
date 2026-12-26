#!/bin/bash

# upload-object-manifest.sh - Upload dynamic object manifest to Cognitive3D platform
#
# API INTERACTION FLOW (aligned with Unity SDK):
#
# 1. Pre-upload Version Check:
#    GET /v0/scenes/{sceneId}
#    - Returns: JSON with versionNumber and versionId
#    - Unity Reference: EditorCore.cs:453-578 (RefreshSceneVersion)
#
# 2. Manifest Upload:
#    POST /v0/objects/{sceneId}?version={versionNumber}
#    - Content-Type: application/json
#    - Unity Reference: EditorCore.cs:2991-3139 (UploadManifest)
#
# WORKFLOW: Run this AFTER uploading all dynamic objects.
# The manifest file ({sceneId}_object_manifest.json) should contain
# all objects you want to display in the dashboard.
#
# IMPORTANT: Version parameter ensures manifest is associated with
# the correct scene version, matching Unity SDK behavior.

# Source shared utilities
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
source "$SCRIPT_DIR/upload-utils.sh"

# Load environment variables from .env file (if present)
load_env_file

# Main function
main() {
  log_warn "This script is deprecated and will be removed in c3d-upload-tools 3.0. Use the cognitive3d-cli-upload binary; see docs/migration-2.0.md."
  # Default values
  SCENE_ID="${C3D_SCENE_ID:-}"
  ENVIRONMENT="${C3D_DEFAULT_ENVIRONMENT:-prod}"
  VERBOSE=false
  DRY_RUN=false

  # Start timing
  local start_time=$(date +%s)
  log_info "Starting object manifest upload process"

  # Parse named arguments
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --scene_id)
        SCENE_ID="$2"
        shift 2
        ;;
      --env)
        ENVIRONMENT="$2"
        shift 2
        ;;
      --verbose)
        VERBOSE=true
        shift
        ;;
      --dry_run)
        DRY_RUN=true
        shift
        ;;
      --help|-h)
        echo "Usage: $0 [--scene_id <scene_id>] --env <prod|dev> [--verbose] [--dry_run]"
        echo "  --scene_id   Scene ID (or set C3D_SCENE_ID environment variable)"
        echo "  --env        Either 'prod' (default) or 'dev'"
        echo "  --verbose    Optional. Enables verbose output"
        echo "  --dry_run    Optional. Preview operations without executing them"
        echo
        echo "Environment Variables:"
        echo "  C3D_DEVELOPER_API_KEY   Your Cognitive3D developer API key"
        echo "  C3D_SCENE_ID            Default scene ID (avoids --scene_id parameter)"
        exit 0
        ;;
      *)
        log_error "Unknown argument: $1"
        echo "Usage: $0 --scene_id <scene_id> --env <prod|dev> [--verbose] [--dry_run]" >&2
        exit 1
        ;;
    esac
  done

  # Use environment variable fallback for scene_id
  if [[ -z "$SCENE_ID" ]]; then
    SCENE_ID="${C3D_SCENE_ID:-}"
    if [[ -n "$SCENE_ID" ]]; then
      log_debug "Using C3D_SCENE_ID from environment: $SCENE_ID"
    fi
  fi
  
  # Validate required arguments
  if [[ -z "$SCENE_ID" ]]; then
    log_error "Missing required argument: --scene_id (not provided as parameter or C3D_SCENE_ID environment variable)"
    echo "Usage: $0 [--scene_id <scene_id>] --env <prod|dev> [--verbose] [--dry_run]" >&2
    echo "       Set C3D_SCENE_ID environment variable to avoid --scene_id parameter" >&2
    exit 1
  fi

  validate_uuid_format "$SCENE_ID" "scene_id"
  validate_environment "$ENVIRONMENT"
  log_info "Using environment: $ENVIRONMENT"

  # Check dependencies and validate API key
  check_dependencies
  validate_api_key

  # Pre-upload version check (Unity SDK Reference: EditorCore.cs:453-578)
  # Get scene version before uploading manifest to ensure version consistency
  log_info "Retrieving current scene version..."
  if get_scene_version "$SCENE_ID" "$ENVIRONMENT"; then
    log_info "Will upload manifest to scene version: $SCENE_VERSION_NUMBER"

    # Validate version number is present
    if [[ -z "$SCENE_VERSION_NUMBER" ]]; then
      log_error "Failed to retrieve scene version number"
      log_error "Cannot upload manifest without version information"
      exit 1
    fi
  else
    log_error "Failed to retrieve scene version information"
    log_error "Manifest upload requires valid scene version"
    exit 1
  fi
  echo "" >&2

  # Set API URL and JSON file
  local ENDPOINT
  ENDPOINT=$(get_api_base_url "$ENVIRONMENT" "objects")
  ENDPOINT+="/$SCENE_ID"

  # Add version parameter (Unity SDK Reference: CognitiveStatics.cs:46-49)
  # Format: /v0/objects/{sceneId}?version={versionNumber}
  ENDPOINT+="?version=${SCENE_VERSION_NUMBER}"
  log_debug "Manifest upload URL with version: $ENDPOINT"

  local MANIFEST_FILE="${SCENE_ID}_object_manifest.json"
  validate_file "$MANIFEST_FILE"
  
  log_debug "Scene ID: $SCENE_ID"
  log_debug "Environment: $ENVIRONMENT"
  log_debug "Endpoint: $ENDPOINT"
  log_debug "Manifest File: $MANIFEST_FILE"

  # Execute POST Request
  if [[ "$DRY_RUN" = true ]]; then
    log_info "DRY RUN - Would execute this curl command:"
    echo "curl --silent --show-error -w '\\n%{http_code}' -X POST '$ENDPOINT' \\"
    echo "  -H 'Content-Type: application/json' \\"
    echo "  -H 'Authorization: APIKEY:DEVELOPER [REDACTED]' \\"
    echo "  --data-binary '@$MANIFEST_FILE'"
    echo ""
    log_info "File that would be uploaded:"
    echo "  - $MANIFEST_FILE"
    log_info "DRY RUN completed"
    log_info "Re-run without --dry_run to perform actual upload"
    exit 0
  fi

  log_info "Uploading object manifest..."
  log_debug "Endpoint: $ENDPOINT"
  log_debug "Manifest file: $MANIFEST_FILE"
  
  local upload_start_time=$(date +%s)
  local RESPONSE
  # --show-error keeps curl quiet on success but surfaces transport-level failures.
  RESPONSE=$(curl --silent --show-error -w "\n%{http_code}" -X POST "$ENDPOINT" \
    -H "Content-Type: application/json" \
    -H "Authorization: APIKEY:DEVELOPER $C3D_DEVELOPER_API_KEY" \
    --data-binary "@$MANIFEST_FILE")
  local upload_end_time=$(date +%s)
  local upload_duration=$((upload_end_time - upload_start_time))

  # Parse response
  parse_http_response "$RESPONSE"
  
  log_info "Upload completed in ${upload_duration} seconds (HTTP $HTTP_STATUS)"

  if [[ "$HTTP_STATUS" -ge 200 && "$HTTP_STATUS" -lt 300 ]]; then
    process_json_response "$HTTP_BODY" "Object manifest upload"
  else
    handle_http_error "$HTTP_STATUS" "$HTTP_BODY" "Object manifest upload"
  fi
  
  # Calculate and log total execution time
  log_execution_time "$start_time" "Object manifest upload process"
}

# Run main
main "$@"
