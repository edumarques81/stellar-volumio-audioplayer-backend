#!/bin/bash
# ============================================================
# Stellar Kiosk - Raspberry Pi 5 with Vulkan GPU Acceleration
# ============================================================
# 
# Graphics Mode: VULKAN (default for RPi 5)
# Compositor: Cage (Wayland)
# Browser: Chromium
#
# Vulkan provides superior performance on RPi 5 VideoCore VII GPU
# compared to OpenGL/GLES backends.
# ============================================================
#
# Installed at /usr/local/bin/stellar-kiosk.sh and launched from
# ~/.bash_profile on the tty1 autologin session (see deploy/README-systemd.md).
# It is NOT a systemd unit, which is why its output has to be captured here by
# hand.
# ============================================================

# --- diagnostic logging (added 2026-12-21) -------------------------------
# cage/chromium inherit these fds, so their stderr lands here too. The kiosk is
# launched from .bash_profile on an autologin tty, so without this its output
# only ever reached /dev/tty1 and was unrecoverable after a reboot.
KIOSK_LOG=/home/eduardo/stellar-kiosk.log
# Keep it bounded: the journal is the system log, this file only exists to
# catch cage/chromium stderr, which the journal never sees. 2 MB is ~50 boots
# worth of Chromium's GPU-init noise.
if [ -f "$KIOSK_LOG" ] && [ "$(stat -c %s "$KIOSK_LOG")" -gt 2097152 ]; then
    tail -c 524288 "$KIOSK_LOG" > "$KIOSK_LOG.tmp" && mv "$KIOSK_LOG.tmp" "$KIOSK_LOG"
fi
exec >>"$KIOSK_LOG" 2>&1
echo "=============================================================="
echo "[stellar-kiosk] start $(date -Is) boot=$(uptime -s) ntp_synced=$(timedatectl show -p NTPSynchronized --value)"
# -------------------------------------------------------------------------

export XDG_RUNTIME_DIR=/run/user/$(id -u)
mkdir -p $XDG_RUNTIME_DIR

# ------------------------------------------------------------------
# Hide the pointer.
#
# The panel is touch-only (ILITEK), but wlroots still renders a cursor for it,
# and that cursor is drawn by the COMPOSITOR, not the page -- so the frontend's
# `cursor: none !important` in app.css cannot suppress it, and it does not show
# up in CDP screenshots either (CDP captures the page, not the compositor).
# cage 0.2.0 has no hide-cursor flag, so point XCursor at a theme whose every
# glyph is a 1x1 fully transparent image. If the theme ever fails to load,
# wlroots falls back to the stock cursor: visible, but harmless.
# Theme built by deploy/install-blank-cursor.sh
# ------------------------------------------------------------------
export XCURSOR_PATH=/usr/local/share/icons:/usr/share/icons
export XCURSOR_THEME=blank
export XCURSOR_SIZE=24

# Wait for Stellar backend to be ready
echo "Waiting for Stellar backend..."
MAX_WAIT=60
WAITED=0
while [ $WAITED -lt $MAX_WAIT ]; do
    if curl -sf http://localhost:3000/socket.io/?EIO=4\&transport=polling > /dev/null 2>&1; then
        echo "Backend ready after ${WAITED}s"
        break
    fi
    sleep 1
    WAITED=$((WAITED + 1))
    if [ $((WAITED % 10)) -eq 0 ]; then
        echo "Still waiting for backend... (${WAITED}s)"
    fi
done

if [ $WAITED -ge $MAX_WAIT ]; then
    echo "Warning: Backend not ready after ${MAX_WAIT}s, starting browser anyway"
fi

exec cage -- chromium-browser \
    --kiosk \
    --noerrdialogs \
    --disable-infobars \
    --disable-session-crashed-bubble \
    --disable-restore-session-state \
    --no-first-run \
    --password-store=basic \
    --remote-debugging-port=9222 \
    --remote-allow-origins=* \
    --ignore-gpu-blocklist \
    --enable-gpu-rasterization \
    --enable-zero-copy \
    --enable-accelerated-2d-canvas \
    --disable-software-rasterizer \
    --use-vulkan \
    --use-angle=vulkan \
    --enable-features=Vulkan,VulkanFromANGLE,DefaultANGLEVulkan,VaapiVideoDecoder,CanvasOopRasterization \
    "http://localhost:3000"
