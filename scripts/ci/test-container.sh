#!/bin/sh
set -eu

image=${YEOUL_CONTAINER_IMAGE:-yeoul:ci}
platform=${YEOUL_CONTAINER_PLATFORM:-linux/amd64}
tmpdir=$(mktemp -d "${TMPDIR:-/tmp}/yeoul-smoke.XXXXXX")
name=${tmpdir##*/}
ca_container=$name-ca
volume=$name
port=
volume_created=0
container_created=0
ca_container_created=0
backup_config=$tmpdir/rhiza-backup.json

cleanup() {
	status=$?
	trap - EXIT HUP INT TERM
	if [ "$container_created" -eq 1 ] && docker container inspect "$name" >/dev/null 2>&1; then
		if docker container inspect --format '{{.State.Running}}' "$name" | grep -q true; then
			docker stop --time 15 "$name" >/dev/null || { printf '%s\n' 'failed to stop smoke container during cleanup' >&2; status=1; }
		fi
		docker rm "$name" >/dev/null || { printf '%s\n' 'failed to remove smoke container during cleanup' >&2; status=1; }
	fi
	if [ "$ca_container_created" -eq 1 ] && docker container inspect "$ca_container" >/dev/null 2>&1; then
		docker rm "$ca_container" >/dev/null || { printf '%s\n' 'failed to remove CA smoke container during cleanup' >&2; status=1; }
	fi
	if [ "$volume_created" -eq 1 ]; then
		docker volume rm "$volume" >/dev/null || { printf '%s\n' 'failed to remove smoke volume during cleanup' >&2; status=1; }
	fi
	if [ -f "$backup_config" ]; then
		rm "$backup_config" || { printf '%s\n' 'failed to remove smoke backup config during cleanup' >&2; status=1; }
	fi
	if [ -f "$tmpdir/ca-certificates.crt" ]; then
		rm -f "$tmpdir/ca-certificates.crt" || { printf '%s\n' 'failed to remove CA bundle during cleanup' >&2; status=1; }
	fi
	rmdir "$tmpdir" || { printf '%s\n' 'failed to remove smoke temporary directory' >&2; status=1; }
	exit "$status"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

if docker container inspect "$name" >/dev/null 2>&1 || docker volume inspect "$volume" >/dev/null 2>&1; then
	printf 'refusing to use pre-existing Docker resource named %s\n' "$name" >&2
	exit 1
fi

if docker image inspect "$image" >/dev/null 2>&1; then
	image_platform=$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$image")
	if [ "$image_platform" != "$platform" ]; then
		printf 'image platform is %s, requested %s\n' "$image_platform" "$platform" >&2
		exit 1
	fi
else
	docker build --platform "$platform" -t "$image" .
fi
user=$(docker image inspect --format '{{.Config.User}}' "$image")
case "$user" in
	''|0|root|0:*)
		printf 'container must run as a non-root user (configured user: %s)\n' "$user" >&2
		exit 1
		;;
esac
if docker container inspect "$ca_container" >/dev/null 2>&1; then
	printf 'refusing to use pre-existing Docker resource named %s\n' "$ca_container" >&2
	exit 1
fi
docker create --name "$ca_container" "$image" >/dev/null
ca_container_created=1
docker cp "$ca_container:/etc/ssl/certs/ca-certificates.crt" "$tmpdir/ca-certificates.crt" >/dev/null
command -v openssl >/dev/null 2>&1 || {
	printf '%s\n' 'openssl is required to validate the container CA bundle' >&2
	exit 1
}
[ -s "$tmpdir/ca-certificates.crt" ] && \
	grep -q -- '-----BEGIN CERTIFICATE-----' "$tmpdir/ca-certificates.crt" && \
	openssl crl2pkcs7 -nocrl -certfile "$tmpdir/ca-certificates.crt" -out /dev/null || {
	printf '%s\n' 'container image is missing a usable system CA bundle' >&2
	exit 1
}
docker rm "$ca_container" >/dev/null
ca_container_created=0
printf '%s\n' '{"Provider":"s3","Endpoint":"127.0.0.1:9000","Bucket":"yeoul-smoke","Prefix":"preflight","Region":"us-east-1","Insecure":true,"AccessKey":"test-access","SecretKey":"test-secret"}' >"$backup_config"
docker run --rm --read-only --mount "type=bind,src=$backup_config,dst=/run/secrets/backup.json,readonly" \
	"$image" --check-config --db /data/preflight.ltdb --listen 127.0.0.1:0 \
	--rhiza-backup-config /run/secrets/backup.json --restore-if-missing >/dev/null
if output=$(docker run --rm --read-only --mount "type=bind,src=$backup_config,dst=/run/secrets/backup.json,readonly" \
	"$image" --check-config --create --rhiza-backup-config /run/secrets/backup.json --restore-if-missing 2>&1); then
	printf '%s\n' 'container accepted --create with --restore-if-missing' >&2
	exit 1
fi
printf '%s\n' "$output" | grep -F -- '--restore-if-missing and --create are mutually exclusive' >/dev/null || {
	printf 'invalid restore combination failed for the wrong reason: %s\n' "$output" >&2
	exit 1
}
if output=$(docker run --rm --read-only "$image" --check-config --restore-if-missing 2>&1); then
	printf '%s\n' 'container accepted --restore-if-missing without a backup config' >&2
	exit 1
fi
printf '%s\n' "$output" | grep -F -- '--restore-if-missing requires --rhiza-backup-config' >/dev/null || {
	printf 'missing backup config failed for the wrong reason: %s\n' "$output" >&2
	exit 1
}
assert_restore_only_rejected() {
	expected=$1
	shift
	if output=$(docker run --rm --read-only --mount "type=bind,src=$backup_config,dst=/run/secrets/backup.json,readonly" \
		"$image" "$@" 2>&1); then
		printf 'container accepted invalid restore-only arguments: %s\n' "$*" >&2
		exit 1
	fi
	printf '%s\n' "$output" | grep -F -- "$expected" >/dev/null || {
		printf 'restore-only arguments failed for the wrong reason (%s): %s\n' "$*" "$output" >&2
		exit 1
	}
}
assert_restore_only_rejected '--restore-if-missing requires --rhiza-backup-config' \
	--restore-if-missing --restore-only
assert_restore_only_rejected '--restore-only requires --restore-if-missing' \
	--db /data/preflight.ltdb --rhiza-backup-config /run/secrets/backup.json --restore-only
assert_restore_only_rejected '--db is required' \
	--rhiza-backup-config /run/secrets/backup.json --restore-if-missing --restore-only
assert_restore_only_rejected '--restore-if-missing and --create are mutually exclusive' \
	--db /data/preflight.ltdb --rhiza-backup-config /run/secrets/backup.json \
	--restore-if-missing --restore-only --create
assert_restore_only_rejected '--restore-only and --check-config are mutually exclusive' \
	--db /data/preflight.ltdb --rhiza-backup-config /run/secrets/backup.json \
	--restore-if-missing --restore-only --check-config
docker volume create "$volume" >/dev/null
volume_created=1

if docker run --rm --read-only --tmpfs /tmp:rw,noexec,nosuid,size=16m --cap-drop=ALL \
	--security-opt=no-new-privileges:true --mount "type=volume,src=$volume,dst=/data" \
	-e YEOUL_HTTP_TOKEN=smoke-token "$image" --db /data/yeoul.ltdb --listen 0.0.0.0:8080 2>/dev/null; then
	printf '%s\n' 'container unexpectedly created a missing database' >&2
	exit 1
fi

docker run -d --name "$name" --read-only --tmpfs /tmp:rw,noexec,nosuid,size=16m --cap-drop=ALL \
	--security-opt=no-new-privileges:true --mount "type=volume,src=$volume,dst=/data" \
	-p 127.0.0.1::8080 "$image" --db /data/yeoul.ltdb --listen 0.0.0.0:8080 --create >/dev/null
container_created=1
port=$(docker port "$name" 8080/tcp | head -n 1 | sed 's/.*://')
[ -n "$port" ] || { printf '%s\n' 'Docker did not publish the container port' >&2; docker logs "$name" >&2; exit 1; }
attempt=0
until curl --fail --silent --show-error "http://127.0.0.1:$port/v1/health" >/dev/null 2>&1; do
	attempt=$((attempt + 1))
	if [ "$attempt" -ge 30 ]; then
		docker logs "$name" >&2
		printf '%s\n' 'unauthenticated container health check timed out' >&2
		exit 1
	fi
	sleep 1
done
docker stop --time 15 "$name" >/dev/null
docker rm "$name" >/dev/null
container_created=0

docker run -d --name "$name" --read-only --tmpfs /tmp:rw,noexec,nosuid,size=16m --cap-drop=ALL \
	--security-opt=no-new-privileges:true --mount "type=volume,src=$volume,dst=/data" \
	-p 127.0.0.1::8080 -e YEOUL_HTTP_TOKEN=smoke-token "$image" --db /data/yeoul.ltdb --listen 0.0.0.0:8080 --create >/dev/null
container_created=1
port=$(docker port "$name" 8080/tcp | head -n 1 | sed 's/.*://')
[ -n "$port" ] || { printf '%s\n' 'Docker did not publish the container port' >&2; docker logs "$name" >&2; exit 1; }
attempt=0
until curl --fail --silent --show-error -H 'Authorization: Bearer smoke-token' \
	"http://127.0.0.1:$port/v1/health" >/dev/null 2>&1; do
	attempt=$((attempt + 1))
	if [ "$attempt" -ge 30 ]; then
		docker logs "$name" >&2
		printf '%s\n' 'container health check timed out' >&2
		exit 1
	fi
	sleep 1
done

status=$(curl --silent --output /dev/null --write-out '%{http_code}' "http://127.0.0.1:$port/v1/health")
[ "$status" = 401 ] || { printf 'unauthenticated health status = %s, want 401\n' "$status" >&2; exit 1; }

curl --fail --silent --show-error -H 'Authorization: Bearer smoke-token' \
	-H 'Content-Type: application/json' \
	-d '{"space_id":"default","episode":{"id":"ep-container-smoke","kind":"note","content":"container persistence smoke"}}' \
	"http://127.0.0.1:$port/v1/episodes" >/dev/null
curl --fail --silent --show-error -H 'Authorization: Bearer smoke-token' \
	"http://127.0.0.1:$port/v1/episodes/ep-container-smoke?space_id=default" | grep -F 'container persistence smoke' >/dev/null

docker stop --time 15 "$name" >/dev/null
docker rm "$name" >/dev/null
container_created=0
docker run -d --name "$name" --read-only --tmpfs /tmp:rw,noexec,nosuid,size=16m --cap-drop=ALL \
	--security-opt=no-new-privileges:true --mount "type=volume,src=$volume,dst=/data" \
	-p 127.0.0.1::8080 -e YEOUL_HTTP_TOKEN=smoke-token "$image" >/dev/null
container_created=1
port=$(docker port "$name" 8080/tcp | head -n 1 | sed 's/.*://')
[ -n "$port" ] || { printf '%s\n' 'Docker did not republish the container port' >&2; docker logs "$name" >&2; exit 1; }
attempt=0
until curl --fail --silent --show-error -H 'Authorization: Bearer smoke-token' \
	"http://127.0.0.1:$port/v1/health" >/dev/null 2>&1; do
	attempt=$((attempt + 1))
	if [ "$attempt" -ge 30 ]; then
		docker logs "$name" >&2
		printf '%s\n' 'container failed to reopen its persisted database' >&2
		exit 1
	fi
	sleep 1
done

curl --fail --silent --show-error -H 'Authorization: Bearer smoke-token' \
	"http://127.0.0.1:$port/v1/episodes/ep-container-smoke?space_id=default" | grep -F 'container persistence smoke' >/dev/null
