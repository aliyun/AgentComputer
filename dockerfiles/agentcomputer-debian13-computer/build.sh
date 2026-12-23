#!/usr/bin/env bash
# Build and inspect locally. Publishing is a separate explicit operation.
#   IMAGE=ecs-guestos-registry.cn-hangzhou.cr.aliyuncs.com/agent-computer/debian_13_desktop TAG=latest ./build.sh
set -euo pipefail
cd "$(dirname "$0")"

IMAGE="${IMAGE:-ecs-guestos-registry.cn-hangzhou.cr.aliyuncs.com/agent-computer/debian_13_desktop}"
TAG="${TAG:-latest}"
PLATFORM="${PLATFORM:-linux/amd64}"

docker build --pull --platform "${PLATFORM}" "$@" -t "${IMAGE}:${TAG}" .
docker image inspect "${IMAGE}:${TAG}" --format 'built {{.RepoTags}} id={{.Id}} platform={{.Os}}/{{.Architecture}} size={{.Size}}'
