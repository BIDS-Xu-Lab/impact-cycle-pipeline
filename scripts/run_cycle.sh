#!/bin/bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$SCRIPT_DIR"

S3_BUCKET="${S3_BUCKET:-spinup-003034-impact-mh-data}"
YES_S3=false
PIPELINE_ARGS=()

usage() {
    cat <<EOF
Usage: ./run_cycle.sh --cycle N --month jan|jul --year YYYY [options]

Required:
  --cycle N          Cycle number (e.g. 3)
  --month jan|jul    Half-year month token
  --year YYYY        Four-digit year

Optional (passed to cycle_pipeline):
  --db NAME          MongoDB database name (skip interactive picker)
  --mongo-uri URI    MongoDB connection URI
  --mappings FILE    Path to site_mappings.csv
  --base-dir DIR     Base directory for output
  --force-dicts      Re-fetch dictionaries even if cached
  --skip-dicts       Skip dictionary fetch phase

Wrapper options:
  --yes-s3           Upload to S3 without prompting
  --help             Show this help

Environment:
  S3_BUCKET          S3 bucket name (default: spinup-003034-impact-mh-data)
  AWS_PROFILE        AWS CLI profile (optional)
EOF
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --yes-s3)
            YES_S3=true
            shift
            ;;
        --help|-h)
            usage
            exit 0
            ;;
        *)
            PIPELINE_ARGS+=("$1")
            shift
            ;;
    esac
done

if [[ ! -x ./cycle_pipeline ]]; then
    echo "Building cycle_pipeline..."
    go build -o cycle_pipeline cycle_pipeline.go
fi

echo ""
./cycle_pipeline "${PIPELINE_ARGS[@]}"
PIPELINE_EXIT=$?

if [[ $PIPELINE_EXIT -ne 0 ]]; then
    exit $PIPELINE_EXIT
fi

CYCLE_NUM=""
CYCLE_MONTH=""
CYCLE_YEAR=""
for ((i = 0; i < ${#PIPELINE_ARGS[@]}; i++)); do
    case "${PIPELINE_ARGS[$i]}" in
        --cycle)
            CYCLE_NUM="${PIPELINE_ARGS[$((i + 1))]:-}"
            ;;
        --month)
            CYCLE_MONTH="${PIPELINE_ARGS[$((i + 1))]:-}"
            ;;
        --year)
            CYCLE_YEAR="${PIPELINE_ARGS[$((i + 1))]:-}"
            ;;
    esac
done

if [[ -z "$CYCLE_NUM" || -z "$CYCLE_MONTH" || -z "$CYCLE_YEAR" ]]; then
    echo "Warning: could not determine cycle directory from arguments; skipping S3 prompt."
    exit 0
fi

CYCLE_DIR="cycle${CYCLE_NUM}_${CYCLE_MONTH}${CYCLE_YEAR}"

if [[ ! -d "$CYCLE_DIR" ]]; then
    echo "Warning: cycle directory $CYCLE_DIR not found; skipping S3 prompt."
    exit 0
fi

echo ""
if [[ "$YES_S3" == true ]]; then
    DO_S3="y"
else
    read -r -p "Push ${CYCLE_DIR} to s3://${S3_BUCKET}/${CYCLE_DIR}/? [y/N] " DO_S3
fi

if [[ "${DO_S3,,}" == "y" || "${DO_S3,,}" == "yes" ]]; then
    echo ""
    echo "Syncing to S3..."
    aws s3 sync "${CYCLE_DIR}/" "s3://${S3_BUCKET}/${CYCLE_DIR}/" \
        --exclude ".DS_Store" --exclude "*.tmp"
    echo ""
    echo "S3 sync complete: s3://${S3_BUCKET}/${CYCLE_DIR}/"
else
    echo ""
    echo "S3 upload skipped. To sync manually:"
    echo "  CYCLE_DIR=${CYCLE_DIR} S3_BUCKET=${S3_BUCKET}"
    echo "  aws s3 sync \"\${CYCLE_DIR}/\" \"s3://\${S3_BUCKET}/\${CYCLE_DIR}/\""
fi
