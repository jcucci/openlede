#!/usr/bin/env bash
set -euo pipefail

if [ "$#" -ne 1 ] || [ -z "$1" ]; then
  echo "Usage: $0 <image-ref>" >&2
  exit 1
fi

IMAGE="$1"
CONTAINER_NAME="openlede-smoke-$$"

cleanup() {
  local status=$?
  if [ "$status" -ne 0 ] && docker ps -a --format '{{.Names}}' | grep -qx "$CONTAINER_NAME"; then
    echo "--- Container logs ($CONTAINER_NAME) ---" >&2
    docker logs "$CONTAINER_NAME" >&2 || true
  fi
  docker rm -f "$CONTAINER_NAME" >/dev/null 2>&1 || true
}
trap cleanup EXIT

echo "==> Smoke check 1/3: openlede help"
help_out="$(docker run --rm "$IMAGE" help)"
echo "$help_out" | grep -q "Usage:"
echo "$help_out" | grep -q "openlede"

echo "==> Smoke check 2/3: openlede serve + /healthz (host port)"
docker run -d \
  --name "$CONTAINER_NAME" \
  -p 127.0.0.1::8080 \
  "$IMAGE" \
  serve -addr :8080 >/dev/null

HOST_ADDR="$(docker port "$CONTAINER_NAME" 8080/tcp | head -n1)"
if [ -z "$HOST_ADDR" ]; then
  echo "Failed to resolve published port for $CONTAINER_NAME" >&2
  exit 1
fi

health_body=""
for _ in $(seq 1 15); do
  if health_body="$(curl -fsS "http://${HOST_ADDR}/healthz" 2>/dev/null)"; then
    break
  fi
  sleep 1
done

if ! printf '%s' "$health_body" | grep -q '"status":"ok"'; then
  echo "Unexpected /healthz response from http://${HOST_ADDR}/healthz: ${health_body:-<empty>}" >&2
  exit 1
fi

echo "==> Smoke check 3/3: in-container wget healthcheck"
in_container_body="$(docker exec "$CONTAINER_NAME" wget -qO- http://127.0.0.1:8080/healthz)"
if ! printf '%s' "$in_container_body" | grep -q '"status":"ok"'; then
  echo "Unexpected in-container /healthz response: ${in_container_body:-<empty>}" >&2
  exit 1
fi

echo "Smoke checks passed for $IMAGE"
