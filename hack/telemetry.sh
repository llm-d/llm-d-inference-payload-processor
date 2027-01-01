#!/usr/bin/env bash

# Copyright 2026 The llm-d Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Generates the trace attribute helpers and catalog from the Weaver registry.
# "verify" compares the output with the committed files without changing them.

set -euo pipefail

case "${1:-}" in
    update|verify) mode=$1 ;;
    *) echo "Usage: $0 update|verify" >&2; exit 2 ;;
esac
cd "$(dirname "${BASH_SOURCE[0]}")/.."
registry=pkg/common/observability/semconv/registry
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# Keep the version and checksums in step with llm-d-router's Dockerfile.builder.
weaver_version=0.27.0
weaver=bin/weaver-$weaver_version
if [[ ! -x "$weaver" ]]; then
    case "$(uname -s)-$(uname -m)" in
        Linux-x86_64) platform=x86_64-unknown-linux-gnu; checksum=7e497eb48215a5240a0bf77747cf431596c468f1039d481807b1f1e096cb5ac2 ;;
        Linux-aarch64) platform=aarch64-unknown-linux-gnu; checksum=5bb1ebc3c5c06ee0ceac8c65243805fe819b1484cb2ca1c22d9941f53c989962 ;;
        Darwin-x86_64) platform=x86_64-apple-darwin; checksum=b5a01ddd360bd27676732fc44922c1fe9e5f494db24c4d353e66e9b97533b70e ;;
        Darwin-arm64) platform=aarch64-apple-darwin; checksum=11c9ce7364b21c9d73a02dc3e448346a2b1db4a06ae6d045cb383eecbfa700b2 ;;
        *) echo "Unsupported Weaver platform: $(uname -s) $(uname -m)" >&2; exit 1 ;;
    esac
    archive="$tmp/weaver.tar.xz"
    curl -sSfL -o "$archive" \
        "https://github.com/open-telemetry/weaver/releases/download/v$weaver_version/weaver-$platform.tar.xz"
    echo "$checksum  $archive" | shasum -a 256 -c - >/dev/null
    tar -xJf "$archive" -C "$tmp"
    mkdir -p bin
    mv "$tmp/weaver-$platform/weaver" "$weaver"
fi

"$weaver" registry check --registry "$registry"
"$weaver" registry generate payload-processor "$tmp/out" \
    --registry "$registry" --templates hack/telemetry/templates
gofmt -w "$tmp/out/pkg/common/observability/semconv/llm_d.go"

status=0
for file in pkg/common/observability/semconv/llm_d.go docs/telemetry.md; do
    if [[ "$mode" == update ]]; then
        cp "$tmp/out/$file" "$file"
    elif ! diff -u "$file" "$tmp/out/$file"; then
        status=1
    fi
done
if [[ "$status" != 0 ]]; then
    echo 'Generated telemetry is stale. Run make update-telemetry.' >&2
fi
exit "$status"
