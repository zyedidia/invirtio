#!/usr/bin/env bash
# Download Chrome for Testing and the WebGL Aquarium, to benchmark WebGL on
# the host's Mesa through virtio-gpu native context and natively.
#
# usage: webgl-fetch.sh [<chrome dir>]
#
# Chrome goes to the Chrome directory, by default build/chrome, and its
# binary is chrome-linux64/chrome there, which bench-gpu -chrome takes. A
# directory that several users share keeps one copy for all of them. The
# aquarium and the files that it loads go to build/webgl-samples, which the
# browser opens as files, with the page at aquarium/aquarium.html. The fetch
# needs git, curl and unzip.

set -euo pipefail

ROOT=$(realpath "$(dirname "$0")/..")
CHROME=$(realpath -m "${1:-$ROOT/build/chrome}")
SAMPLES=$ROOT/build/webgl-samples
CHROME_VERSION=158.0.8127.107
CHROME_MD5=56a25965e442d768136724f0c1c5e2cc
SAMPLES_REV=6d56695888ec72b1ef2674498e307f1ab4310226

if [ ! -x "$CHROME/chrome-linux64/chrome" ] ||
    [ "$("$CHROME/chrome-linux64/chrome" --version | awk '{print $NF}')" != "$CHROME_VERSION" ]; then
    rm -rf "$CHROME/chrome-linux64"
    mkdir -p "$CHROME"
    curl -fL -o "$CHROME/chrome-linux64.zip" \
        "https://storage.googleapis.com/chrome-for-testing-public/$CHROME_VERSION/linux64/chrome-linux64.zip"
    echo "$CHROME_MD5  $CHROME/chrome-linux64.zip" | md5sum -c --quiet
    unzip -q -d "$CHROME" "$CHROME/chrome-linux64.zip"
    rm "$CHROME/chrome-linux64.zip"
fi

if [ ! -d "$SAMPLES" ]; then
    git clone --filter=blob:none --no-checkout \
        https://github.com/WebGLSamples/WebGLSamples.github.io.git "$SAMPLES"
fi
git -C "$SAMPLES" sparse-checkout set aquarium tdl khronos jquery-ui-1.8.2.custom
git -C "$SAMPLES" checkout -q "$SAMPLES_REV"
