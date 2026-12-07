#!/usr/bin/env bash
# Build the tracker and deploy it to the marina server.
#
# The repository used to carry a prebuilt marina-bay-linux, and the deploy
# copied that file rather than building the checked-out branch. It therefore
# shipped whatever commit last committed the binary — two test sessions were
# spent measuring fixes that were not in the running build. So this script
# builds from the working tree every time, stamps the commit into the binary,
# and refuses to report success until the running server reports that commit
# back from GET /api/version.
#
# Usage:
#   ./deploy.sh                      # build, upload, restart, verify
#   DRY_RUN=1 ./deploy.sh            # build and verify locally, upload nothing
#   ./deploy.sh --skip-tests         # when you already just ran them
#
# Configuration, by environment variable:
#   DEPLOY_HOST    required, e.g. ubuntu@203.0.113.10
#   DEPLOY_PATH    remote path for the binary  (default /home/ubuntu/marina-bay)
#   DEPLOY_RESTART remote command that restarts the service
#                  (default: sudo systemctl restart marina-bay)
#                  Override it if the server is not run by systemd, e.g.
#                  DEPLOY_RESTART='pkill -f marina-bay; nohup ./marina-bay &'
#   DEPLOY_URL     base URL to verify against  (default http://<host-part>:8080)
#   SSH_KEY        identity file               (default ssh's own default)
#
# Put the real values in a local, untracked file and source it:
#   echo 'export DEPLOY_HOST=ubuntu@203.0.113.10' > .deploy.env   # gitignored
#   . .deploy.env && ./deploy.sh

set -euo pipefail

cd "$(dirname "$0")"

SKIP_TESTS=0
for arg in "$@"; do
	case "$arg" in
	--skip-tests) SKIP_TESTS=1 ;;
	-h | --help)
		sed -n '2,30p' "$0" | sed 's/^# \{0,1\}//'
		exit 0
		;;
	*)
		echo "deploy: unknown argument: $arg" >&2
		exit 2
		;;
	esac
done

DEPLOY_PATH="${DEPLOY_PATH:-/home/ubuntu/marina-bay}"
DEPLOY_RESTART="${DEPLOY_RESTART:-sudo systemctl restart marina-bay}"
OUT=build/marina-bay-linux

# --- identify the build ------------------------------------------------------

if ! command -v git >/dev/null || ! git rev-parse --git-dir >/dev/null 2>&1; then
	echo "deploy: not a git checkout; refusing to build an unidentifiable binary" >&2
	exit 1
fi

SHA="$(git rev-parse --short HEAD)"
BRANCH="$(git rev-parse --abbrev-ref HEAD)"
STAMP="$SHA"

# A dirty tree is allowed but marked, so a binary built from uncommitted work
# can never be mistaken for the commit it was based on.
if ! git diff-index --quiet HEAD -- 2>/dev/null; then
	STAMP="$SHA-dirty"
	echo "deploy: WARNING working tree has uncommitted changes; stamping $STAMP"
fi

echo "deploy: branch $BRANCH, building $STAMP"

# --- test --------------------------------------------------------------------

if [ "$SKIP_TESTS" -eq 0 ]; then
	echo "deploy: running tests"
	go test ./... >/dev/null
else
	echo "deploy: skipping tests (--skip-tests)"
fi

# --- build -------------------------------------------------------------------

# CGO off keeps the binary static, so it runs on the server whatever libc is
# there. GOARCH is pinned because the host is x86-64: a silent arm64 build
# would simply fail to exec.
mkdir -p build
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build \
	-trimpath -ldflags "-s -w -X main.version=$STAMP" -o "$OUT" .

# Check the stamp survived the link, before anything is shipped.
GOT="$("$OUT" -version)"
if [ "$GOT" != "$STAMP" ]; then
	echo "deploy: built binary reports version '$GOT', expected '$STAMP'" >&2
	exit 1
fi
echo "deploy: built $OUT ($(du -h "$OUT" | cut -f1)), reports $GOT"

if [ "${DRY_RUN:-0}" != "0" ]; then
	echo "deploy: DRY_RUN set, stopping before upload"
	exit 0
fi

# --- upload and restart ------------------------------------------------------

if [ -z "${DEPLOY_HOST:-}" ]; then
	echo "deploy: DEPLOY_HOST is not set (e.g. ubuntu@203.0.113.10); see the header of this script" >&2
	exit 2
fi

SSH_OPTS=()
if [ -n "${SSH_KEY:-}" ]; then
	SSH_OPTS=(-i "$SSH_KEY")
fi

HOSTPART="${DEPLOY_HOST#*@}"
DEPLOY_URL="${DEPLOY_URL:-http://$HOSTPART:8080}"

# Upload beside the live path, then move into place: a half-copied binary
# never becomes the one systemd starts.
echo "deploy: uploading to $DEPLOY_HOST:$DEPLOY_PATH"
scp "${SSH_OPTS[@]}" -q "$OUT" "$DEPLOY_HOST:$DEPLOY_PATH.new"
ssh "${SSH_OPTS[@]}" "$DEPLOY_HOST" \
	"chmod +x '$DEPLOY_PATH.new' && mv '$DEPLOY_PATH.new' '$DEPLOY_PATH' && $DEPLOY_RESTART"

# --- verify ------------------------------------------------------------------

# The whole point of the script. Without this the deploy is a hope.
echo "deploy: waiting for $DEPLOY_URL/api/version to report $STAMP"
for _ in $(seq 1 30); do
	RUNNING="$(curl -fsS --max-time 3 "$DEPLOY_URL/api/version" 2>/dev/null |
		sed -n 's/.*"version" *: *"\([^"]*\)".*/\1/p')" || RUNNING=""
	if [ "$RUNNING" = "$STAMP" ]; then
		echo "deploy: OK — $DEPLOY_URL is running $STAMP"
		exit 0
	fi
	sleep 1
done

echo "deploy: FAILED — $DEPLOY_URL reports '${RUNNING:-no response}', expected '$STAMP'" >&2
echo "deploy: the upload or the restart did not take effect; the old build is probably still running" >&2
exit 1
