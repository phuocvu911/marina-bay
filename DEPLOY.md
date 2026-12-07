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

## One-time setup on an Oracle Cloud VM

Do these once, on a fresh instance. Step 3 is the one that catches people:
Oracle has **two** firewalls and opening only the cloud one looks exactly like
the server being down.

### 1. Check the instance architecture

This decides what the binary is compiled for. Oracle's free tier offers both
AMD (`VM.Standard.E2.1.Micro`, x86-64) and Ampere ARM (`VM.Standard.A1.Flex`,
aarch64), and a binary for the wrong one simply fails to execute.

```sh
ssh ubuntu@<server-ip> uname -m
```

- `x86_64` → nothing to do; `deploy.sh` targets amd64.
- `aarch64` → edit the `GOARCH=amd64` in `deploy.sh` to `GOARCH=arm64`.

### 2. Open the port in the VCN

In the OCI console: **Networking → Virtual Cloud Networks → your VCN →
Subnets → your subnet → Security Lists → Default Security List → Add Ingress
Rule**.

| Field | Value |
|---|---|
| Stateless | No |
| Source CIDR | `0.0.0.0/0`, or the marina's public IP as `x.x.x.x/32` if it is static |
| IP Protocol | TCP |
| Destination Port Range | `8080` |

Prefer the `/32`. `/ingest` has no authentication, so a world-open port lets
anyone post fabricated sightings into the tracker.

### 3. Open the port on the instance itself

Oracle's Ubuntu images ship with restrictive `iptables` INPUT rules, which
survive the cloud rule above and silently drop the gateways' connections.
Check what is there first:

```sh
ssh ubuntu@<server-ip>
sudo iptables -L INPUT -n --line-numbers
```

If you see a `REJECT` or `DROP` at the end and nothing for 8080, insert a rule
ahead of it and persist it:

```sh
sudo iptables -I INPUT 1 -p tcp --dport 8080 -m state --state NEW -j ACCEPT
sudo netfilter-persistent save      # apt install iptables-persistent if missing
```

If `ufw` is active on your image instead, use `sudo ufw allow 8080/tcp`. Check
with `sudo ufw status`; on stock Oracle Ubuntu it is usually inactive.

### 4. Create the service

```sh
sudo tee /etc/systemd/system/marina-bay.service >/dev/null <<'EOF'
[Unit]
Description=Marina asset tracker
After=network-online.target

[Service]
ExecStart=/home/ubuntu/marina-bay
Restart=always
RestartSec=2
User=ubuntu
Environment=LISTEN_ADDR=:8080

[Install]
WantedBy=multi-user.target
EOF
sudo systemctl daemon-reload
sudo systemctl enable marina-bay
```

Do not start it yet — there is no binary at that path until the first deploy.

### 5. Allow the restart without a password prompt

`deploy.sh` runs the restart over a non-interactive ssh session, so a sudo
password prompt would hang it.

```sh
echo 'ubuntu ALL=(ALL) NOPASSWD: /bin/systemctl restart marina-bay' |
  sudo tee /etc/sudoers.d/marina-bay
sudo chmod 440 /etc/sudoers.d/marina-bay
```

### 6. Deploy

From your laptop, in the checkout:

```sh
cat > .deploy.env <<'EOF'
export DEPLOY_HOST=ubuntu@<server-ip>
export SSH_KEY=~/.ssh/<your-new-key>
EOF
. .deploy.env && ./deploy.sh
```

It will not claim success unless the server reports back the commit it built.

### 7. Confirm from outside

From a machine that is not the VM — this is what the gateways will experience:

```sh
curl http://<server-ip>:8080/api/version    # {"version":"<sha>"}
curl http://<server-ip>:8080/api/gateways
open http://<server-ip>:8080/               # the map UI
```

If `/api/version` answers over ssh on the box but not from outside, it is a
firewall layer, not the app. Re-check steps 2 and 3 in that order.

## If the server is not run by systemd

Set `DEPLOY_RESTART` to whatever does restart it, instead of step 4 above:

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

## Day-to-day operation on the VM

```sh
sudo systemctl status marina-bay          # running? since when?
sudo journalctl -u marina-bay -f          # live log, including each sighting with -verbose
sudo journalctl -u marina-bay | grep "asset tracker"   # which build, each restart
curl localhost:8080/api/version           # which build, right now
```

Resource use is small — the binary is ~12 MB and all state is in memory for a
handful of assets — so the free-tier shapes are ample. Nothing is written to
disk, so there is nothing to rotate or clean up except the journal.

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
