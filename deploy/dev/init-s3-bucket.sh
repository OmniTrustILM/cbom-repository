#!/bin/sh
set -eu

: "${S3_ENDPOINT:?Set the development S3 endpoint}"
: "${S3_BUCKET:?Set the development bucket}"

export AWS_EC2_METADATA_DISABLED=true AWS_MAX_ATTEMPTS=1 AWS_PAGER=

s3() {
    aws --endpoint-url "$S3_ENDPOINT" --cli-connect-timeout 2 --cli-read-timeout 2 \
        --no-cli-pager "$@"
}

attempt=1
while [ "$attempt" -le 30 ]; do
    if s3 s3api head-bucket --bucket "$S3_BUCKET" 2>/dev/null; then
        exit 0
    fi
    if error=$(s3 s3 mb "s3://$S3_BUCKET" 2>&1); then
        exit 0
    fi
    if [ "$attempt" -eq 30 ]; then
        printf 'Unable to initialize the development S3 bucket %s.\n%s\n' "$S3_BUCKET" "$error" >&2
        exit 1
    fi
    attempt=$((attempt + 1))
    sleep 2
done
