#!/usr/bin/env bash
# Build and inspect locally. Publishing is a separate explicit operation.
#   IMAGE=ecs-guestos-registry.cn-hangzhou.cr.aliyuncs.com/agent-computer/alibaba_cloud_linux_4_desktop TAG=latest ./build.sh
#   Extra docker build arguments are forwarded, e.g. --build-arg PIP_INDEX_URL=https://mirrors.cloud.tencent.com/pypi/simple
set -euo pipefail
cd "$(dirname "$0")"

IMAGE="${IMAGE:-ecs-guestos-registry.cn-hangzhou.cr.aliyuncs.com/agent-computer/alibaba_cloud_linux_4_desktop}"
TAG="${TAG:-latest}"
PLATFORM="${PLATFORM:-linux/amd64}"

docker build --pull --platform "${PLATFORM}" "$@" -t "${IMAGE}:${TAG}" .
docker image inspect "${IMAGE}:${TAG}" --format 'built {{.RepoTags}} id={{.Id}} platform={{.Os}}/{{.Architecture}} size={{.Size}}'
