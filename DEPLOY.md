# Deploying the tracker

`deploy.sh` builds from the working tree, uploads, restarts, and then
**verifies that the running server reports the commit it just shipped**. It
exits non-zero if it doesn't.

That last step is the reason the script exists. The repository used to carry a
prebuilt `marina-bay-linux`, and the deploy copied that file instead of
building the checked-out branch — so it shipped whatever commit had last
committed the binary. Two test sessions were spent measuring fixes that were
not in the running build. Compiled binaries are now gitignored, and nothing
can be deployed without the server proving which commit it runs.

## One-time setup

Put the real target in a local file. It is gitignored; do not commit it.

```sh
cat > .deploy.env <<'EOF'
export DEPLOY_HOST=ubuntu@<server-ip>
export SSH_KEY=~/.ssh/marina        # omit to use ssh's default identity
EOF
```

If the server is run by systemd, something like this as
`/etc/systemd/system/marina-bay.service`:

```ini
[Unit]
Description=Marina asset tracker
After=network-online.target

[Service]
ExecStart=/home/ubuntu/marina-bay
Restart=always
User=ubuntu
Environment=LISTEN_ADDR=:8080

[Install]
WantedBy=multi-user.target
```

```sh
sudo systemctl enable --now marina-bay
```

If it is **not** run by systemd, set `DEPLOY_RESTART` to whatever does restart
it, e.g.

```sh
export DEPLOY_RESTART='pkill -f marina-bay; cd /home/ubuntu && nohup ./marina-bay >> tracker.log 2>&1 &'
```

## Deploying

```sh
. .deploy.env && ./deploy.sh
```

```
deploy: branch claude/split-ema-alpha, building 0746284
deploy: running tests
deploy: built build/marina-bay-linux (12M), reports 0746284
deploy: uploading to ubuntu@<server-ip>:/home/ubuntu/marina-bay
deploy: waiting for http://<server-ip>:8080/api/version to report 0746284
deploy: OK — http://<server-ip>:8080 is running 0746284
```

A failure looks like this, and means the old build is still serving:

```
deploy: FAILED — http://<server-ip>:8080 reports '38c66a1', expected '0746284'
```

Other modes:

```sh
DRY_RUN=1 ./deploy.sh      # build and self-check, upload nothing
./deploy.sh --skip-tests   # when you just ran them
./deploy.sh --help
```

The script refuses to build outside a git checkout, and marks a binary built
from uncommitted changes as `<sha>-dirty` so it can never be mistaken for the
commit it was based on.

## Checking what is running, at any time

```sh
curl http://<server-ip>:8080/api/version     # {"version":"0746284"}
ssh ubuntu@<server-ip> ./marina-bay -version # the file on disk, without restarting
```

Ask this first whenever behaviour doesn't match the code you are reading.

## Gateways

Point each G1-E at `POST http://<server-ip>:8080/ingest`, JSON mode. Confirm
within a couple of seconds:

```sh
curl http://<server-ip>:8080/api/gateways   # a heartbeat per gateway MAC
curl http://<server-ip>:8080/api/log        # recent sightings, as JSON
```

## Two things this does not solve

**State is not persisted.** This branch keeps everything in memory, so a
restart — including every deploy — loses all positions and last-seen times.
The SQLite persistence and retention sweeper were written on a branch whose
pull request was closed unmerged; they are recoverable but not here.

**Positions are not calibrated.** `txPowerRef` and `pathLossN` in `tracker.go`
imply distances of a few metres where the gateways are 38–80 m apart, so the
distance circles cannot intersect and the reported position is a geometric
artifact rather than a measurement. Zone resolution is unaffected and works.
Fixing it needs one on-site reading: a beacon at a tape-measured distance from
a known gateway, and the RSSI it reports.

## Credentials

A private key was committed to this repository earlier and the repository is
public. It is removed from the current tree, but **removal is not rotation** —
the key is still in git history and must be treated as compromised: remove it
from the server's `authorized_keys`, generate a new one, and check that host's
auth log. Keys belong in `~/.ssh`, never in the repo; `.gitignore` now covers
the usual filenames.
