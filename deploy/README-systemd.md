# Stellar Backend — systemd unit

## Unit file

`stellar-backend.service` is the production systemd unit for the Stellar audio
backend running on the Raspberry Pi 5. It uses `Type=notify` so systemd blocks
dependent units until the process signals `READY=1` (sent by the backend
immediately after binding the TCP listener, regardless of MPD or cache state).

## Required environment file

Create `/etc/stellar-backend/env` on the Pi with the following keys.
The file is loaded via `EnvironmentFile=` so values must NOT be quoted and
must NOT contain `export`.

```
# AI / enrichment
ANTHROPIC_API_KEY=sk-ant-...
ANTHROPIC_MODEL=claude-haiku-4-5-20251001

# Fanart.tv
FANART_API_KEY=...

# Shared bearer tokens for sidecar daemons
STELLAR_AIRPLAY_KEY=<random-token>
STELLAR_SPECTRUM_KEY=<random-token>

# Comma-separated IPs/CIDRs allowed to trigger shutdown/reboot
STELLAR_POWER_TRUSTED_REMOTES=192.168.1.0/24

# Comma-separated IPs/CIDRs allowed to trigger the drop-box ingest
# (ingest:status / ingest:preview / ingest:commit). Loopback is always
# allowed, so the LCD kiosk needs no entry here — this exists for the
# iPhone remote. Set to the LAN subnet rather than the phone's address:
# the phone is on DHCP and a pinned IP breaks on the next lease.
STELLAR_INGEST_TRUSTED_REMOTES=192.168.1.0/24

# Optional. VU meter / spectrum broadcast rate, frames per second.
# Default 20. Omit it unless the meter is costing more than it is worth:
# it is the one knob that dials back a load the kiosk and the backend
# carry while audio is playing, without a rebuild. Measured on the Pi,
# 20 fps costs ~1.1 pp of one core in the backend over 10.8, and 6 fps
# costs ~2 pp less again. The audio path is unaffected at any of these
# (verified by hw_ptr drift and avail_max at 44.1 and 192 kHz) — the
# needle is a nicety, bit-perfect playback is not, so this exists to be
# turned down if that ever stops being true. A value that is not a
# positive integer is logged and ignored.
#STELLAR_SPECTRUM_FPS=20
```

### Keys that MUST be absent or blank on a Pi-resident deployment

The following env vars activate the Mac-proxy code paths (M1.C remote mode).
Leave them unset so the Pi binary uses in-process LCD, local mounts, and
localhost MPD.

- `STELLAR_MOUNT_REMOTE_URL` — must be absent/blank
- `STELLAR_MOUNT_REMOTE_TOKEN` — must be absent/blank
- `STELLAR_LCD_REMOTE_URL` — must be absent/blank
- `STELLAR_LCD_REMOTE_TOKEN` — must be absent/blank
- `STELLAR_MPD_HOST` — must be absent/blank (the unit passes `-mpd-host 127.0.0.1`
  on the command line, which takes precedence; do not re-set it here)

## Install steps

```bash
# 1. Copy the unit to the system directory
sudo cp deploy/stellar-backend.service /etc/systemd/system/

# 2. Create the environment file (see above for required keys)
sudo mkdir -p /etc/stellar-backend
sudo nano /etc/stellar-backend/env        # fill in the keys
sudo chmod 600 /etc/stellar-backend/env   # keep secrets readable by root only

# 3. Grant the power actions (see "Why sudo" below) — REQUIRED for the
#    Reboot / Shutdown buttons to do anything at all
printf 'eduardo ALL=(ALL) NOPASSWD: /sbin/shutdown, /sbin/reboot\n' \
  | sudo tee /etc/sudoers.d/stellar-power >/dev/null
sudo chmod 440 /etc/sudoers.d/stellar-power
sudo visudo -c -f /etc/sudoers.d/stellar-power   # must print "parsed OK"

# 4. Reload systemd and enable the unit
sudo systemctl daemon-reload
sudo systemctl enable --now stellar-backend

# 5. Verify
systemctl status stellar-backend
journalctl -u stellar-backend -f
```

### Why sudo is required for shutdown / reboot

`User=eduardo` is deliberate — the backend must never run as root. But
`/sbin/shutdown` is a symlink to `systemctl`, so it asks polkit for
`org.freedesktop.login1.{power-off,reboot}`, and a systemd service has no
logind session for polkit to call "active". It therefore resolves as `any` →
`auth_admin_keep` and is refused. Against the live process:

```
$ pkcheck --action-id org.freedesktop.login1.reboot \
          --process $(systemctl show -p MainPID --value stellar-backend)
Authorization requires authentication and -u wasn't passed.
```

`DefaultShutdown` / `DefaultReboot` (`internal/transport/socketio/system_actions.go`)
therefore exec `sudo -n /sbin/shutdown …`. `-n` is non-interactive on purpose:
on a host missing the drop-in the call fails instantly with a reportable error
instead of parking a goroutine on a password prompt nobody can answer.

**This failed silently for months.** The auth gate passed, `pushShutdownNotice`
went out, the UI said "Rebooting in 3 seconds…", the exec was refused, and the
error went to the log and nowhere else. Both UI surfaces now listen for
`system:action:error`, and `deploy/verify-cutover.sh` gate **P1** asserts the
sudoers grant resolves (`sudo -n -l /sbin/shutdown`) so it cannot regress
unnoticed.

## Readiness probe

Consumers (kiosk, healthcheck scripts, CI smoke tests) should poll `GET /ready`
instead of `/health`.

| Endpoint | Returns 200 when |
|---|---|
| `/health` | HTTP server is reachable and MPD responds to Ping |
| `/ready`  | MPD connected **AND** cache loaded (AlbumCount > 0, not building) |

Example response when ready:

```json
{"ready":true,"mpd":"connected","cache":{"albums":312,"building":false},"airplay":{"active":false}}
```

Example response when cache is still building (503):

```json
{"ready":false,"mpd":"connected","cache":{"albums":0,"building":true},"airplay":{"active":false}}
```

AirPlay state (`airplay.active`) is informational — it never causes a 503.

## Watchdog

The unit sets `WatchdogSec=30`. The backend pings `WATCHDOG=1` every 10 s
(below the recommended `WatchdogSec / 2` threshold). If the main goroutine
deadlocks and the ping goroutine stops being scheduled, systemd will restart
the service after 30 s.

## CAP_SYSLOG

`AmbientCapabilities=CAP_SYSLOG` lets the Phase-2 xrun tailer read
`/dev/kmsg` as user `eduardo` (non-root). Remove this if the xrun tailer
is disabled or if the Pi image policy forbids ambient capabilities.

## Do NOT add RT scheduling

`CPUSchedulingPolicy=fifo` / `CPUSchedulingPriority` are deliberately absent.
Real-time scheduling is reserved for the `mpd.service` unit so audio wins CPU
time during periods of contention. The backend is capped at `Nice=5` and
`CPUWeight=50`.

## The VU meter tap is not an MPD output any more

`/etc/mpd.conf` used to declare two outputs: `USB DAC` and `Spectrum FIFO` (the
LCD VU meter). They were **not** independent. MPD returns a decoded chunk to its
shared `MusicBuffer` pool only once *every* enabled output has consumed it, so a
second output sits on the DAC's critical path **by construction** and stalls the
decoder feeding it. MPD reports that as the misleading `alsa_output: Decoder is
too slow; playing silence to avoid xrun`.

Removing the resampler from that output (`format "*:16:2"`, 2026-08-26) cut the
dropout rate roughly 10x and eliminated the `too slow` line entirely, but it did
**not** solve the problem — the coupling is architectural, not a tuning knob. A
residual ~1 XRUN per 5-10 min survived it. The tap now lives in an ALSA
`type meter` PCM with a custom scope plugin, so MPD has exactly one output and no
shared pool is involved.

**→ `deploy/README-alsa-tap.md`** for the design, config, build steps, and the
two traps (`-DPIC`; alsa-lib's s16 scope aborting mpd on DSD).

Also rejected by measurement, do not retry: pinning or demoting the
`output:Spectrum` thread (made it *worse* — a slower consumer stalls `player`
longer), a cheaper `samplerate_converter`, and a larger `audio_buffer_size`.

The backend side is unchanged: it drains the FIFO unconditionally and applies the
frame rate by discarding windows, never by declining to read
(`internal/infra/spectrum`). It recovers the actual rate from how fast windows
arrive and remaps its bins, holding the drawn range at the 48 kHz Nyquist so the
meter looks identical whatever the album's rate.

**If you change the FIFO framing, `FFTSize` or `FPS`, the reader must still drain
at the full write rate.** `TestReaderDrainsIndependentlyOfTheFrameRate` guards it.

Diagnosing a suspected recurrence — anything but a flat near-zero line is the bug:

```bash
BE=$(sudo lsof /tmp/mpd_spectrum.fifo | awk '/^stellar/{print $2; exit}')
FD=$(sudo lsof /tmp/mpd_spectrum.fifo | awk '/^stellar/{print $4; exit}' | tr -d rw)
sudo python3 -c "import fcntl,termios,array,os,time
f=os.open(f'/proc/$BE/fd/$FD',os.O_RDONLY|os.O_NONBLOCK)
while True:
    b=array.array('i',[0]); fcntl.ioctl(f,termios.FIONREAD,b,True); print(b[0]); time.sleep(1)"
sudo journalctl -u mpd -f | grep "too slow"
```

---

## The LCD kiosk and its watchdog

The kiosk is **not** a systemd unit. `getty@tty1` autologins `eduardo`, and
`~/.bash_profile` `exec`s `/usr/local/bin/stellar-kiosk.sh` when `$(tty)` is
`/dev/tty1`. That script waits (max 60 s) for the backend's socket.io endpoint,
then `exec`s `cage -- chromium-browser --kiosk … http://localhost:3000`.

Install it from `deploy/stellar-kiosk.sh`:

```bash
sudo install -m 0755 deploy/stellar-kiosk.sh /usr/local/bin/stellar-kiosk.sh
```

Because it runs from a tty session and not a unit, **nothing it or Chromium
prints reaches the journal.** The script therefore redirects its own stdout and
stderr (which cage and Chromium inherit) to `~/stellar-kiosk.log`, self-trimmed
at 2 MB. That file is where Chromium's GPU/EGL errors land; `journalctl` will
never show them.

### Recovering a black kiosk

`stellar-kiosk-watchdog.timer` fires `stellar-kiosk-watchdog.py` every 30 s
(first run at `OnBootSec=45s`). It inspects the live page over CDP on
`127.0.0.1:9222` and takes one of two actions:

| Page state | Action |
|---|---|
| URL is `""`, `about:blank`, or `chrome-error://…` | `Page.navigate` to `$KIOSK_URL` |
| URL fine but `window.__stellarHeartbeat` older than `$STALE_MS` | `Page.reload` |
| URL fine, heartbeat fresh or absent | nothing |

**`KIOSK_URL` must match the URL in `stellar-kiosk.sh`.** It defaults to
`http://localhost:3000` and the unit sets it explicitly.

The navigate-vs-reload split is load-bearing. On 2026-12-21 the kiosk came up
after a power cycle with a Chromium startup tab whose navigation never
committed: `Page.getNavigationHistory` held a single entry with `url: ""` and
`location.href === "about:blank"`, while cage, Chromium, MPD and the backend
were all healthy and `/ready` returned 200. The watchdog detected it correctly
and issued `Page.reload` — which is a **no-op against a tab that has never
committed a navigation**. It logged `Page.reload issued` every 30 s for 7 h 45 m
and the panel stayed black the whole time. A single `Page.navigate` restored it
instantly.

Triaging a black panel, in order:

```bash
# 1. Is the page actually loaded? An empty url is the failure above.
curl -s localhost:9222/json/list | python3 -c \
  'import sys,json;[print(repr(t["url"]),repr(t["title"])) for t in json.load(sys.stdin)]'

# 2. Is the compositor painting? ~3.5 KB == a solid fill; a real frame is ~400 KB.
#    grim captures the COMPOSITOR; a CDP screenshot captures only the page.
XDG_RUNTIME_DIR=/run/user/1000 WAYLAND_DISPLAY=wayland-0 grim /tmp/k.png

# 3. Is the output even enabled?
XDG_RUNTIME_DIR=/run/user/1000 WAYLAND_DISPLAY=wayland-0 wlr-randr

# 4. Chromium's own stderr — not in the journal.
tail -50 ~/stellar-kiosk.log

# 5. Force a watchdog pass now rather than waiting for the timer.
sudo systemctl start stellar-kiosk-watchdog.service
journalctl -u stellar-kiosk-watchdog.service -n 20
```

### Timestamps in early-boot logs are wrong, and it matters

The Pi 5 has no RTC battery, so `fake-hwclock` restores the clock from the last
shutdown and `systemd-timesyncd` corrects it ~45 s into the boot. Every journal
entry before that correction carries the **previous shutdown's** timestamp. A
`journalctl --since "<today's boot time>"` therefore silently hides the entire
early boot, including every kiosk and compositor message. Use
`journalctl -b <boot-id>` and read from the top instead, and expect
`journalctl --list-boots` to show this boot starting days ago.

This was tested as a cause of the blank kiosk and **ruled out**: a deliberate
boot with the clock set two days back, jumping forward mid-startup, brought the
kiosk up normally.
