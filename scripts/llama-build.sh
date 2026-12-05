#!/usr/bin/env bash
# Build llama.cpp's llama-bench and llama-simple with the Vulkan backend, to
# benchmark LLM inference on the host's Mesa through virtio-gpu native
# context and natively, and download the model that they run.
#
# usage: llama-build.sh
#
# The sources go to build/llama-src, the build tree to build/llama-build, and
# the model to build/llm. The binaries are build/llama-build/bin/llama-bench and
# llama-simple, which checks the output of a fixed prompt.
# The build needs a C++ compiler, git, cmake, ninja, the Vulkan and SPIR-V
# headers and glslc (apt install cmake ninja-build libvulkan-dev
# spirv-headers glslc).

set -euo pipefail

ROOT=$(realpath "$(dirname "$0")/..")
SRC=$ROOT/build/llama-src
OUT=$ROOT/build/llama-build
LLM=$ROOT/build/llm
TAG=b12463
MODEL=Llama-3.2-1B-Instruct-Q4_K_M.gguf
MODEL_REV=067b946cf014b7c697f3654f621d577a3e3afd1c
MODEL_SHA256=6f85a640a97cf2bf5b8e764087b1e83da0fdb51d7c9fab7d0fece9385611df83

if [ ! -d "$SRC" ]; then
    git clone --depth 1 --branch "$TAG" \
        https://github.com/ggml-org/llama.cpp.git "$SRC"
fi
if [ "$(git -C "$SRC" describe --tags --exact-match 2>/dev/null)" != "$TAG" ]; then
    echo "${0##*/}: $SRC is not at $TAG, remove it to clone it again" >&2
    exit 1
fi

cmake -S "$SRC" -B "$OUT" -G Ninja -DCMAKE_BUILD_TYPE=Release \
    -DGGML_VULKAN=ON -DLLAMA_CURL=OFF
cmake --build "$OUT" --target llama-bench llama-simple

mkdir -p "$LLM"
if ! echo "$MODEL_SHA256  $LLM/$MODEL" | sha256sum -c --status 2>/dev/null; then
    curl -fL -o "$LLM/$MODEL.part" \
        "https://huggingface.co/bartowski/Llama-3.2-1B-Instruct-GGUF/resolve/$MODEL_REV/$MODEL"
    echo "$MODEL_SHA256  $LLM/$MODEL.part" | sha256sum -c --quiet
    mv "$LLM/$MODEL.part" "$LLM/$MODEL"
fi
