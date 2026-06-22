#!/usr/bin/env python3
"""
provision_modem.py — One-time production provisioning for a Sierra Wireless
MC7700 (LTE-capable variant) on a Raspberry Pi running Debian 13 (Trixie).

Flow:
  [Step 1] Reset modem (clean slate)
  [Step 2] Switch USB composition to QMI (AT!UDPID=68a2) if not already
  [Step 3] Install ModemManager + NetworkManager if missing
             — and MASK ModemManager before installing, so its postinst
               cannot auto-enable it. We need exclusive ownership of the
               ttyUSB AT ports for Steps 1, 2, and 4a. MM will be unmasked
               and started in Step 4b once all AT work is done.
  [Step 4] Provision: SIM check, COPS, band-lock (NA), RAT auto, APN, GPS NVRAM
           + NetworkManager connection profile (IPv4, roaming, autoconnect)
  [Step 5] Bring up + verify connectivity bound to the cellular interface
  [Step 6] Enable GPS via ModemManager (NMEA + MS-Based A-GPS)
  [Step 6b] Install + enable the application systemd service (runs in-place
            from this repo dir, after ModemManager, logging to ./log.log)
  [Step 7] Final reboot (or shutdown with --shutdown), so first boot proves
           end-to-end autoconnect + GPS-from-NVRAM + app service start.

Design notes:
  - ModemManager and the AT phase cannot coexist on the same ttyUSB.
    MM probes and claims AT ports as soon as it sees the modem; pyserial
    then either gets EBUSY or has its responses stolen. So we MASK MM
    (systemctl mask) for the entire AT phase, then unmask in Step 4b.
    Stopping alone isn't enough — udev rules re-launch MM when the modem
    re-enumerates after AT!RESET. Mask blocks that.
  - AT is used only for things ModemManager can't do on this modem:
      composition switch (!UDPID), Sierra unlock (!ENTERCND), band group
      (!BAND), RAT (!SELRAT), GPS NVRAM (!CUSTOM, !GPSSUPLURL, !GPSAUTOSTART).
    Everything else goes through mmcli / nmcli once MM is up.
  - For every AT 'set' we first run the matching '=?' and '?' query and log
    both, so if the set fails you can see the supported values right there
    in the log. Queries that aren't implemented just log "no introspection".
  - 'sh' is used for mmcli/nmcli to keep the calls readable.

Dependencies (auto-installed by Step 3 if missing):
  python3-serial   pyserial (AT over tty)
  python3-sh       sh library (clean subprocess)
  modemmanager     mmcli
  network-manager  nmcli
  usbutils         lsusb
  libmbim-utils    (mbimcli, used by MM internally for some modems)

Run:  sudo python3 provision_modem.py
      sudo python3 provision_modem.py --force            # ignore state flag
      sudo python3 provision_modem.py --skip-final-reset # faster dev cycle

GPS NOTE: the modem's GPS engine autostarts from NVRAM on every boot. Read
position with:  mmcli -m any --location-get
Don't also read raw NMEA from the NMEA tty while MM owns GPS.
"""

import argparse
import logging
import os
import re
import shutil
import subprocess
import sys
import time

# ============================================================
# Configuration — edit these for your deployment
# ============================================================

# AT ports in each USB composition (with fallback).
AT_PORT_DIRECTIP          = "/dev/ttyUSB3"
AT_PORT_DIRECTIP_FALLBACK = "/dev/ttyUSB2"
AT_PORT_QMI               = "/dev/ttyUSB2"
AT_PORT_QMI_FALLBACK      = "/dev/ttyUSB1"

QMI_DEV = "/dev/cdc-wdm0"

USB_VID      = "1199"
PID_DIRECTIP = "68a3"
PID_QMI      = "68a2"

# Cellular
APN           = "OSC"
BAND_INDEX    = "07"     # 07 = North America (LTE B4/B17 + 3G/2G fallback)
SELRAT_INDEX  = "00"     # 00 = Automatic
CND_PASSWORD  = "A710"   # Sierra engineering unlock

# GPS
GPS_ENABLE       = True
SUPL_SERVER      = "supl.google.com:7275"
GPS_FIX_RATE_SEC = 5
# AT!GPSAUTOSTART = <enable>,<fixtype>,<maxtime>,<maxdist>,<fixrate>
#   fixtype 2 = MS-Based A-GPS; maxdist large => time-driven only.
GPS_AUTOSTART = f"1,2,255,1000000,{GPS_FIX_RATE_SEC}"

# NetworkManager
CONN_NAME = "mc7700"

# Application service.
APP_BINARY      = "main"                       # compiled Go binary in the repo
APP_SERVICE     = "mc7700-sensor.service"      # unit name we install
APP_SERVICE_SRC = "mc7700-sensor.service"      # template file alongside this script
APP_LOG         = "log.log"                    # written in the repo dir
SYSTEMD_DIR     = "/etc/systemd/system"
APP_DIR_TOKEN   = "__APP_DIR__"                # placeholder in the template

# Bookkeeping
STATE_DIR  = "/var/lib/lte-provision"
STATE_FLAG = os.path.join(STATE_DIR, "provisioned")
LOG_FILE   = "/var/log/lte-provision.log"

# Timeouts (seconds)
REENUM_TIMEOUT    = 90
MM_DETECT_TIMEOUT = 120
CONNECT_TIMEOUT   = 90
COPS_WAIT_SEC     = 30

# ============================================================
# Logging
# ============================================================

log = logging.getLogger("provision")


def setup_logging():
    log.setLevel(logging.DEBUG)
    fmt = logging.Formatter("%(asctime)s %(levelname)-7s %(message)s", "%H:%M:%S")
    sh_handler = logging.StreamHandler(sys.stdout)
    sh_handler.setFormatter(fmt)
    log.addHandler(sh_handler)
    try:
        fh = logging.FileHandler(LOG_FILE)
        fh.setFormatter(fmt)
        log.addHandler(fh)
    except OSError:
        log.warning("Could not open %s for logging (continuing).", LOG_FILE)


def banner(text):
    """Print a section banner so the operator can see flow at a glance."""
    bar = "─" * max(60, len(text) + 4)
    log.info(bar)
    log.info("  %s", text)
    log.info(bar)


# ============================================================
# Lazy imports for libraries we may need to install first
# ============================================================

serial = None      # pyserial — imported after Step 3 if needed
sh_lib = None      # sh — imported after Step 3 if needed


def _try_import_serial():
    global serial
    if serial is not None:
        return True
    try:
        import serial as _s
        serial = _s
        return True
    except ImportError:
        return False


def _try_import_sh():
    global sh_lib
    if sh_lib is not None:
        return True
    try:
        import sh as _sh
        sh_lib = _sh
        return True
    except ImportError:
        return False


# ============================================================
# Step 3 — Install missing dependencies (runs first so the rest works)
# ============================================================

def _mask_modem_consumers():
    """Stop AND mask anything that grabs the ttyUSB ports while we do AT.

    Masking (not just stopping) is essential: when AT!RESET re-enumerates
    the modem, udev rules can restart ModemManager automatically. Masking
    blocks that. We unmask later in ensure_services().
    """
    consumers = ["ModemManager", "ofono"]
    for svc in consumers:
        # is-enabled returns non-zero for "not-found", "masked", etc. — fine.
        _, _ = cli("systemctl", "stop",    svc, ok_codes=(0, 1, 5))
        _, _ = cli("systemctl", "mask",    svc, ok_codes=(0, 1, 5))
        log.info("  Masked %s (will unmask after AT phase).", svc)


def install_dependencies():
    """apt-install required tools + python libs that aren't present.

    CRITICAL: ModemManager is masked BEFORE installation so its postinst
    cannot auto-enable it. We must own the AT ports exclusively for
    Steps 1, 2, and 4a — MM grabs ttyUSB* the moment it sees the modem
    and either steals responses or holds the port outright.
    """
    tool_to_pkg = {
        "lsusb":   "usbutils",
        "mmcli":   "modemmanager",
        "nmcli":   "network-manager",
        "mbimcli": "libmbim-utils",
    }
    missing = set()
    for tool, pkg in tool_to_pkg.items():
        if shutil.which(tool) is None:
            missing.add(pkg)
            log.info("Need '%s' (provides %s)", pkg, tool)

    if not _try_import_serial():
        missing.add("python3-serial")
        log.info("Need 'python3-serial' (pyserial AT helper)")
    if not _try_import_sh():
        missing.add("python3-sh")
        log.info("Need 'python3-sh' (clean subprocess wrapper)")

    if missing:
        log.info("Installing: %s", ", ".join(sorted(missing)))
        # Mask MM/ofono BEFORE apt-install so postinst can't auto-enable.
        # (We need `sh` for cli(); if it's not available yet, use a tiny
        #  inline call before the import lands.)
        if _try_import_sh():
            _mask_modem_consumers()
        else:
            # Pre-install path: sh isn't importable yet. Use subprocess.
            for svc in ("ModemManager", "ofono"):
                subprocess.run(["systemctl", "stop", svc],
                               capture_output=True, check=False)
                subprocess.run(["systemctl", "mask", svc],
                               capture_output=True, check=False)
            log.info("  Pre-masked ModemManager + ofono (will unmask later).")

        subprocess.run(["apt-get", "update", "-qq"], check=True, timeout=180)
        subprocess.run(
            ["apt-get", "install", "-y", "--no-install-recommends", *sorted(missing)],
            check=True, timeout=600,
        )

        if not _try_import_serial():
            sys.exit("Installed python3-serial but cannot import 'serial'.")
        if not _try_import_sh():
            sys.exit("Installed python3-sh but cannot import 'sh'.")

        # Now that sh is available, ensure mask is still in place. apt's
        # postinst can re-enable units; re-mask defensively.
        _mask_modem_consumers()
    else:
        log.info("All dependencies already installed.")
        # Even if nothing was installed, MM may already be running from a
        # previous boot. Mask it before we touch AT ports.
        _mask_modem_consumers()


# ============================================================
# CLI helpers (mmcli / nmcli / lsusb) via the `sh` library
# ============================================================

def cli(name, *args, ok_codes=(0,), timeout=60, check=False):
    """Run a CLI via sh. Returns (stdout:str, returncode:int).

    ok_codes : exit codes treated as success (not logged as failure).
    check    : if True, raise RuntimeError on any non-ok exit code. Use this
               for steps that MUST succeed (e.g. creating the NM connection).
               When False (default), a failure is logged at ERROR and the
               exit code is returned for the caller to inspect.
    """
    fn = getattr(sh_lib, name)
    pretty = f"{name} {' '.join(map(str, args))}"
    try:
        result = fn(*args, _timeout=timeout, _ok_code=list(ok_codes))
        out = str(result)
        log.debug("$ %s\n%s", pretty, out.rstrip() or "(no output)")
        return out, 0
    except sh_lib.ErrorReturnCode as e:
        stdout = e.stdout.decode(errors="ignore")
        stderr = e.stderr.decode(errors="ignore").strip()
        # A non-ok exit that wasn't in ok_codes is a real failure → ERROR,
        # not DEBUG, so it's visible without turning on debug logging.
        log.error("$ %s -> exit %d", pretty, e.exit_code)
        if stderr:
            log.error("  stderr: %s", stderr)
        if check:
            raise RuntimeError(f"Command failed (exit {e.exit_code}): {pretty}\n{stderr}")
        return stdout, e.exit_code
    except sh_lib.TimeoutException:
        log.error("$ %s -> TIMED OUT", pretty)
        raise


def lsusb_pid():
    """Return '68a2', '68a3', or None."""
    out, _ = cli("lsusb")
    out = out.lower()
    if f"{USB_VID}:{PID_QMI}" in out:
        return PID_QMI
    if f"{USB_VID}:{PID_DIRECTIP}" in out:
        return PID_DIRECTIP
    return None


def wait_for_pid(target_pid, timeout=REENUM_TIMEOUT, require_qmi_dev=False):
    log.info("Waiting for modem at PID %s (up to %ds)...", target_pid, timeout)
    deadline = time.time() + timeout
    while time.time() < deadline:
        if lsusb_pid() == target_pid:
            if not require_qmi_dev or os.path.exists(QMI_DEV):
                log.info("Modem is at PID %s.", target_pid)
                time.sleep(3)  # settle: udev + MM probing
                return
        time.sleep(2)
    raise TimeoutError(f"Modem did not reach PID {target_pid} in time.")


# ============================================================
# AT helper with built-in "query before set" debug visibility
# ============================================================

class AT:
    """Minimal AT session with introspective set commands."""

    def __init__(self, port, baud=115200):
        self.port = port
        self.ser = serial.Serial(port, baud, timeout=1)
        log.debug("AT port opened: %s @ %d", port, baud)

    def close(self):
        try:
            self.ser.close()
        except Exception:
            pass

    # ---- low-level send/recv ----

    def cmd(self, command, wait=3.0, required=True):
        """Send one AT command; return raw response text.

        required=True raises if no OK is seen.
        """
        self.ser.reset_input_buffer()
        self.ser.write((command + "\r\n").encode())
        deadline = time.time() + wait
        buf = ""
        while time.time() < deadline:
            chunk = self.ser.read(256).decode(errors="ignore")
            if chunk:
                buf += chunk
                if (re.search(r"\b(OK|ERROR)\b", buf)
                        or "+CME ERROR" in buf or "+CMS ERROR" in buf):
                    break
            else:
                time.sleep(0.05)
        resp = buf.strip()
        log.debug("AT> %s", command)
        for line in (resp or "(no response)").splitlines():
            log.debug("AT<   %s", line)
        if required and "OK" not in resp:
            raise RuntimeError(f"AT not OK: {command!r} -> {resp!r}")
        return resp

    def send_noreply(self, command):
        log.debug("AT> %s  (fire-and-forget)", command)
        self.ser.write((command + "\r\n").encode())
        time.sleep(0.5)

    # ---- introspective helpers ----

    def _query(self, base_cmd, suffix):
        """Run AT<base><suffix>. Returns response or None if ERROR/not supported."""
        query_cmd = base_cmd + suffix
        try:
            resp = self.cmd(query_cmd, wait=3.0, required=False)
            if "OK" not in resp:
                log.debug("    %s -> not supported / ERROR (skipping)", query_cmd)
                return None
            return resp
        except Exception as e:
            log.debug("    %s -> exception %s (skipping)", query_cmd, e)
            return None

    def query_then_set(self, base_cmd, value, required=True, label=None):
        """The debug-friendly setter.

        For 'AT!BAND' / value=07:
          1. Run 'AT!BAND=?'  -> log supported values (or note ERROR)
          2. Run 'AT!BAND?'   -> log current value     (or note ERROR)
          3. Run 'AT!BAND=07' -> set

        If step 3 fails, the log right above it shows exactly which values
        were legal and what the previous value was — making "why ERROR?"
        debuggable from the log alone.
        """
        nice = label or base_cmd
        log.info("  → %s := %s", nice, value)

        supported = self._query(base_cmd, "=?")
        if supported is not None:
            log.info("    supported values:")
            for line in supported.splitlines():
                line = line.strip()
                if line and line != "OK":
                    log.info("      %s", line)
        else:
            log.info("    (no '=?' introspection on this command)")

        current = self._query(base_cmd, "?")
        if current is not None:
            log.info("    current value:")
            for line in current.splitlines():
                line = line.strip()
                if line and line != "OK":
                    log.info("      %s", line)
        else:
            log.info("    (no '?' introspection on this command)")

        set_cmd = f"{base_cmd}={value}"
        try:
            self.cmd(set_cmd, required=required)
            log.info("    OK ✓")
        except RuntimeError as e:
            log.error("    SET FAILED: %s", e)
            if required:
                raise


def probe_at_port(primary, fallback):
    """Open whichever of primary/fallback answers 'AT' with OK."""
    last_error = None
    for port in (primary, fallback):
        if not port or not os.path.exists(port):
            log.debug("Port %s does not exist, skipping.", port)
            continue
        try:
            at = AT(port)
        except (OSError, IOError) as e:
            # Most common cause: ModemManager (or ofono) has the port open.
            # Mask should have prevented this — but flag it loudly.
            errno_str = getattr(e, "errno", "?")
            log.error("Cannot open %s (errno=%s): %s", port, errno_str, e)
            log.error("  → If MM is active it will hold the AT ports. Check:")
            log.error("       systemctl is-active ModemManager")
            log.error("       sudo fuser %s", port)
            last_error = e
            continue
        try:
            resp = at.cmd("AT", wait=2.0, required=False)
            if "OK" in resp:
                if port != primary:
                    log.warning("AT responded on %s (fallback), not configured primary %s.",
                                port, primary)
                log.info("AT port: %s", port)
                return at
            at.close()
        except Exception as e:
            log.debug("Probe of %s failed: %s", port, e)
            last_error = e
    raise RuntimeError(
        f"No AT port responded. Tried: {primary}, {fallback}. "
        f"Last error: {last_error}")


# ============================================================
# Post-reset settle helpers
# ============================================================

POST_RESET_SETTLE_SEC = 20    # minimum quiet time after any modem reset / first open
SIM_READY_TIMEOUT_SEC = 60    # max time to wait for SIM to finish initializing


def post_reset_settle(label="post-reset"):
    """Block for POST_RESET_SETTLE_SEC. Use after any AT!RESET or initial
    open to let the modem's USB stack, baseband, and SIM finish booting.

    The 20 s number isn't arbitrary: on SWI9200X the SIM init can run
    18-25 s after the USB ports re-appear, and AT+CPIN? returns
    '+CME ERROR: SIM busy' for the entire window if you ask too early.
    """
    log.info("Settling %ds (%s)...", POST_RESET_SETTLE_SEC, label)
    time.sleep(POST_RESET_SETTLE_SEC)


def wait_for_sim_ready(at, timeout=SIM_READY_TIMEOUT_SEC, poll=2.0):
    """Poll AT+CPIN? until the SIM reports READY (or a terminal error).

    Distinguishes three states:
      - 'READY'        -> done, return True
      - 'SIM busy'     -> transient, keep polling
      - 'SIM not inserted' / 'SIM failure' / 'SIM PIN' -> terminal, raise

    The post_reset_settle() before this still matters: it keeps the
    early polls from spamming the modem while the baseband is still
    booting. The poll loop here handles the residual variance
    (different SIMs/carriers take 20-45 s in our experience).
    """
    log.info("Waiting for SIM to become ready (up to %ds)...", timeout)
    deadline = time.time() + timeout
    last_seen = ""
    while time.time() < deadline:
        resp = at.cmd("AT+CPIN?", wait=3.0, required=False)
        last_seen = resp.strip()

        if "READY" in resp:
            log.info("  SIM READY ✓")
            return True

        # Terminal failures — no amount of waiting helps.
        terminal_markers = (
            "SIM not inserted",
            "SIM failure",
            "SIM removed",
            "SIM PIN",          # locked SIM — user action required
            "SIM PUK",          # locked SIM, PIN retries exhausted
            "PH-SIM PIN",       # phone-SIM lock
        )
        for marker in terminal_markers:
            if marker in resp:
                raise RuntimeError(
                    f"SIM is in a state we cannot recover from: {marker!r}. "
                    f"Full response: {resp!r}")

        # Transient — usually 'SIM busy' or no response yet.
        if "SIM busy" in resp:
            log.debug("  SIM still busy, retrying in %.1fs...", poll)
        else:
            log.debug("  No READY yet (%r), retrying in %.1fs...", last_seen[:60], poll)
        time.sleep(poll)

    raise RuntimeError(
        f"SIM did not become READY within {timeout}s. Last response: {last_seen!r}")


# ============================================================
# Step 1 — Initial reset
# ============================================================

def initial_reset(current_composition_pid):
    banner("[Step 1] Initial reset for clean state")
    primary, fallback = (
        (AT_PORT_DIRECTIP, AT_PORT_DIRECTIP_FALLBACK)
        if current_composition_pid == PID_DIRECTIP
        else (AT_PORT_QMI, AT_PORT_QMI_FALLBACK)
    )
    at = probe_at_port(primary, fallback)
    try:
        at.send_noreply("AT!RESET")
    finally:
        at.close()
    time.sleep(5)
    wait_for_pid(current_composition_pid,
                 require_qmi_dev=(current_composition_pid == PID_QMI))
    # SIM + baseband boot continues after USB re-enumeration. Without this
    # settle, AT+CPIN? in Step 4a comes back as '+CME ERROR: SIM busy'.
    post_reset_settle("after Step 1 reset")


# ============================================================
# Step 2 — Switch USB composition to QMI
# ============================================================

def switch_to_qmi(at):
    banner("[Step 2] Switching USB composition to QMI (AT!UDPID=68a2)")
    at.query_then_set("AT!UDPID", PID_QMI, required=True, label="USB PID")
    at.send_noreply("AT!RESET")
    at.close()
    time.sleep(5)
    wait_for_pid(PID_QMI, require_qmi_dev=True)
    # The modem is back on USB, but the SIM/baseband boot is still in
    # progress. We don't open an AT session right after this (the next
    # AT phase happens in the "already QMI" path of main, gated by another
    # initial_reset) — but if a caller does, they need the settle.
    post_reset_settle("after Step 2 composition switch")


# ============================================================
# Step 4a — AT provisioning (band, RAT, APN, GPS NVRAM)
# ============================================================

def provision_via_at(at):
    banner("[Step 4a] AT provisioning (band, RAT, APN, GPS NVRAM)")

    # SIM may still be initializing after the reset that brought us here.
    # initial_reset() settled 20s, but SIM init varies by carrier; this
    # polling helper handles the residual jitter and distinguishes
    # 'SIM busy' (transient — keep polling) from 'SIM not inserted' or
    # 'SIM PIN' (terminal — bail with a clear message).
    wait_for_sim_ready(at)

    log.info("Setting verbose error reporting (AT+CMEE=2)...")
    at.cmd("AT+CMEE=2")

    log.info("Triggering automatic operator selection (AT+COPS=0)...")
    # Strict mode: must return OK. COPS_WAIT_SEC gives ample time for the
    # command to be accepted (note: OK signals the selection mode was set,
    # not that registration completed — registration continues async).
    at.cmd("AT+COPS=0", wait=COPS_WAIT_SEC, required=True)

    log.info("Unlocking Sierra engineering commands (AT!ENTERCND)...")
    at.cmd(f'AT!ENTERCND="{CND_PASSWORD}"')

    # --- Band group ---
    at.query_then_set("AT!BAND", BAND_INDEX, required=True,
                      label="Band group (07 = North America)")

    # --- RAT selection ---
    at.query_then_set("AT!SELRAT", SELRAT_INDEX, required=True,
                      label="RAT (00 = Automatic, LTE preferred + fallback)")

    # --- APN (PDP context 1) ---
    log.info("Defining PDP context 1 (APN=%r, IPv4)...", APN)
    # AT+CGDCONT does support '=?' (lists supported PDP types). Show it.
    supported = at._query("AT+CGDCONT", "=?")
    if supported:
        for line in supported.splitlines():
            line = line.strip()
            if line and line != "OK":
                log.info("    supported: %s", line)
    current = at._query("AT+CGDCONT", "?")
    if current:
        log.info("    current contexts:")
        for line in current.splitlines():
            line = line.strip()
            if line and line != "OK":
                log.info("      %s", line)
    at.cmd(f'AT+CGDCONT=1,"IP","{APN}"')
    log.info("    OK ✓")

    if GPS_ENABLE:
        # --- GPS NVRAM: engine enable, SUPL server, autostart ---
        log.info("Configuring GPS in modem NVRAM...")

        # AT!CUSTOM uses a DIFFERENT grammar:  AT!CUSTOM="NAME",VALUE
        # (comma, not '='). It also doesn't support '=?'/'?' introspection.
        # Reading a single custom value uses:  AT!CUSTOM="NAME"
        # (no value -> returns the current setting).
        log.info("  → GPS engine enable (AT!CUSTOM=\"GPSENABLE\",1)")
        # Read current value first. AT!CUSTOM="NAME" (no value) returns the
        # current setting, e.g.:  !CUSTOM: "GPSENABLE",1
        current = at.cmd('AT!CUSTOM="GPSENABLE"', required=False)
        # "enabled" = a line that pairs GPSENABLE with a 1.
        already_on = re.search(r'GPSENABLE"?\s*,\s*1\b', current) is not None
        set_resp = at.cmd('AT!CUSTOM="GPSENABLE",1', required=False)
        if "OK" in set_resp:
            log.info("    OK ✓")
        elif already_on:
            # Some firmwares return ERROR when setting a custom flag to its
            # existing value. If it already reads as enabled, treat as OK.
            log.info("    set returned ERROR but value already reads as 1 — OK ✓")
        else:
            raise RuntimeError(
                f"Could not enable GPS engine. set -> {set_resp!r}, "
                f"current -> {current!r}")

        # These two use the standard '=<value>' grammar.
        at.query_then_set("AT!GPSSUPLURL", f'"{SUPL_SERVER}"', required=True,
                          label="SUPL server (for A-GPS)")
        at.query_then_set("AT!GPSAUTOSTART", GPS_AUTOSTART, required=True,
                          label="GPS autostart (MS-Based, 5s rate)")

    log.info("Final radio/registration snapshot (AT!GSTATUS?)...")
    gs = at.cmd("AT!GSTATUS?", required=False)
    for line in gs.splitlines():
        line = line.strip()
        if line and line != "OK":
            log.info("  %s", line)


# ============================================================
# Step 4b — Services + NetworkManager connection
# ============================================================

def ensure_services():
    banner("[Step 4b] ModemManager + NetworkManager")

    # AT phase is done — unmask the modem consumers we masked in Step 3.
    # 'enable --now' below would otherwise silently fail on a masked unit.
    log.info("Unmasking modem consumers (AT phase is complete)...")
    for svc in ("ModemManager", "ofono"):
        cli("systemctl", "unmask", svc, ok_codes=(0, 1, 5))

    # Old manual QMI stack, if present.
    for svc in ("qmi-connect.service", "qmi-connect-watchdog.service"):
        cli("systemctl", "stop",    svc, ok_codes=(0, 1, 5))
        cli("systemctl", "disable", svc, ok_codes=(0, 1, 5))

    # dhcpcd vs NetworkManager.
    out, _ = cli("systemctl", "is-active", "dhcpcd", ok_codes=(0, 3))
    if out.strip() == "active":
        log.info("Disabling dhcpcd (conflicts with NetworkManager)...")
        cli("systemctl", "disable", "--now", "dhcpcd", check=True)

    log.info("Enabling ModemManager + NetworkManager services...")
    cli("systemctl", "enable", "--now", "ModemManager", check=True)
    cli("systemctl", "enable", "--now", "NetworkManager", check=True)


def wait_for_modemmanager():
    log.info("Waiting for ModemManager to detect the modem (up to %ds)...", MM_DETECT_TIMEOUT)
    deadline = time.time() + MM_DETECT_TIMEOUT
    while time.time() < deadline:
        out, _ = cli("mmcli", "-L")
        m = re.search(r"/Modem/(\d+)", out)
        if m:
            idx = m.group(1)
            log.info("  ModemManager modem index: %s", idx)
            return idx
        time.sleep(4)
    raise TimeoutError("ModemManager did not detect the modem. "
                       "Check: journalctl -u ModemManager -b")


def log_modem_identity(idx):
    """Log IMEI / model / signal — useful for fleet records."""
    out, _ = cli("mmcli", "-m", idx)
    for key in ("model:", "imei:", "operator name:", "state:",
                "signal quality:", "access tech:"):
        for line in out.splitlines():
            if key in line.lower():
                log.info("  %s", line.strip())
                break


def create_nm_connection():
    banner("[Step 4c] NetworkManager connection profile")
    log.info("Creating connection %r ...", CONN_NAME)
    # Idempotent: ok if it doesn't exist (exit 10 = "unknown connection").
    cli("nmcli", "connection", "delete", CONN_NAME, ok_codes=(0, 10))
    # NOTE: IPv4-only is enforced via ipv4.method/ipv6.method below. We do
    # NOT set 'gsm.ip-type' — that property does not exist in all NM
    # versions (and your build rejects it). 'ipv6.method disabled' is what
    # actually prevents a dual-stack PDP request.
    # check=True: connection creation is critical; if nmcli rejects any
    # property, fail loudly here instead of silently continuing to the
    # 'connection up' step (which would then fail with a confusing
    # "unknown connection" error).
    cli("nmcli", "connection", "add",
        "type", "gsm",
        "con-name", CONN_NAME,
        "ifname", "*",
        "apn", APN,
        "gsm.home-only", "no",
        "ipv4.method", "auto",
        "ipv6.method", "disabled",
        "connection.autoconnect", "yes",
        "connection.autoconnect-retries", "0",
        check=True)
    # No post-add 'connection show' needed: check=True above already makes
    # a failed 'add' raise. nmcli does not return success for a failed add,
    # so if we got here the profile exists. (A 'connection show' here would
    # only read the on-disk profile — fast in principle — but right after
    # 'systemctl enable --now NetworkManager' the D-Bus can be briefly busy,
    # so we avoid an unnecessary call that could stall.)
    log.info("  Profile created ✓")


# ============================================================
# Step 5 — Bring up + cellular-bound test
# ============================================================

def find_cellular_iface():
    out, _ = cli("nmcli", "-g", "GENERAL.IP-IFACE", "connection", "show", CONN_NAME)
    iface = out.strip()
    if iface:
        return iface
    out, _ = cli("nmcli", "-t", "-f", "DEVICE,STATE,CONNECTION", "device", "status")
    for line in out.splitlines():
        parts = line.split(":")
        if len(parts) >= 3 and parts[2] == CONN_NAME:
            return parts[0]
    return ""


def bring_up_and_test():
    banner("[Step 5] Bring connection up + verify on cellular interface")
    # Strict mode: the connection must come up now. (autoconnect=yes still
    # applies at runtime, but for provisioning we require a live data path.)
    cli("nmcli", "connection", "up", CONN_NAME,
        timeout=CONNECT_TIMEOUT, check=True)

    iface = find_cellular_iface()
    if not iface:
        raise RuntimeError(
            "Could not determine the cellular interface for the active "
            "connection — cannot verify connectivity.")

    log.info("Cellular interface: %s", iface)

    # CRITICAL: bind ping to the cellular iface so WiFi can't fake a pass.
    # ping exit codes: 0 = reply, 1 = no reply, 2 = error. Only 0 passes.
    out, rc = cli("ping", "-c", "3", "-W", "5", "-I", iface, "1.1.1.1",
                  ok_codes=(0, 1, 2))
    if rc != 0:
        raise RuntimeError(
            f"Cellular IP connectivity FAILED on {iface} (ping 1.1.1.1 "
            f"returned {rc}). Aborting — the device has no working data path.\n{out}")
    log.info("Cellular IP connectivity PASSED via %s ✓", iface)

    out, rc = cli("ping", "-c", "2", "-W", "5", "-I", iface, "google.com",
                  ok_codes=(0, 1, 2))
    if rc != 0:
        raise RuntimeError(
            "DNS resolution over cellular FAILED. Aborting. If the carrier "
            "doesn't push DNS, set static DNS and re-run:\n"
            f"  nmcli connection modify {CONN_NAME} ipv4.dns '8.8.8.8 1.1.1.1' "
            "ipv4.ignore-auto-dns yes")
    log.info("DNS-over-cellular PASSED ✓")


# ============================================================
# Step 6 — GPS via ModemManager
# ============================================================

def _mmcli_location_help():
    """Return the set of --location-* flags this mmcli build supports."""
    out, _ = cli("mmcli", "--help-location", ok_codes=(0, 1))
    if not out.strip():
        # Older mmcli puts location flags under the main --help.
        out, _ = cli("mmcli", "--help-all", ok_codes=(0, 1))
    flags = set(re.findall(r"--location-[a-z0-9-]+", out))
    log.debug("mmcli supports location flags: %s", ", ".join(sorted(flags)) or "(none found)")
    return flags


def enable_gps_mm(idx):
    if not GPS_ENABLE:
        return
    banner("[Step 6] Enabling GPS via ModemManager (NMEA + MS-Based A-GPS)")

    # IMPORTANT: the GPS engine + NMEA stream already autostart from the
    # modem's NVRAM (AT!GPSAUTOSTART set in Step 4a). These mmcli calls only
    # tell ModemManager to EXPOSE that data via its API (mmcli --location-get).
    # Flag names vary by MM version, so we detect what's supported instead of
    # hardcoding — and we DON'T hard-fail if a flag is missing, because GPS
    # still works at the modem level regardless.

    supported = _mmcli_location_help()

    # Candidate flags, in order of preference. We pick the first supported
    # name for each capability.
    nmea_candidates = ["--location-enable-gps-nmea", "--location-enable-nmea"]
    agps_candidates = ["--location-enable-agps-msb", "--location-enable-agps-msa",
                       "--location-enable-agps", "--location-enable-msb"]

    actions = []
    nmea_flag = next((f for f in nmea_candidates if f in supported), None)
    if nmea_flag:
        actions.append(nmea_flag)
    else:
        log.warning("  No NMEA enable flag supported by this mmcli — skipping. "
                    "(GPS NMEA still autostarts from modem NVRAM.)")

    agps_flag = next((f for f in agps_candidates if f in supported), None)
    if agps_flag:
        actions.append(agps_flag)
    else:
        log.warning("  No A-GPS enable flag supported by this mmcli — skipping. "
                    "(SUPL/A-GPS still configured in modem NVRAM.)")

    if actions:
        log.info("  Enabling location via: %s", " ".join(actions))
        # Not check=True: a failure here doesn't break GPS (NVRAM owns it).
        _, rc = cli("mmcli", "-m", idx, *actions, ok_codes=(0,))
        if rc != 0:
            log.warning("  mmcli location-enable returned %d. GPS still works "
                        "via NVRAM autostart; MM API exposure may be limited.", rc)
    else:
        log.warning("  No usable location-enable flags; relying entirely on "
                    "modem NVRAM autostart for GPS.")

    # SUPL server (only if the flag exists).
    if "--location-set-supl-server" in supported:
        _, rc = cli("mmcli", "-m", idx,
                    f"--location-set-supl-server={SUPL_SERVER}", ok_codes=(0, 1))
        if rc != 0:
            log.warning("  Could not set SUPL via mmcli (already set in NVRAM).")
    else:
        log.info("  (mmcli has no SUPL flag; SUPL already set in modem NVRAM.)")

    # Always show final status for the record.
    out, _ = cli("mmcli", "-m", idx, "--location-status", ok_codes=(0, 1))
    log.info("Location status:")
    for line in out.splitlines():
        if line.strip():
            log.info("  %s", line.rstrip())


# ============================================================
# Step 6b — Install + enable the application systemd service
# ============================================================

def script_dir():
    """Absolute directory of this script — i.e. the in-place repo/clone dir
    where the compiled binary, config.yaml, and the .service template live."""
    return os.path.dirname(os.path.abspath(__file__))


def install_app_service():
    banner("[Step 6b] Installing application service")

    app_dir   = script_dir()
    binary    = os.path.join(app_dir, APP_BINARY)
    template  = os.path.join(app_dir, APP_SERVICE_SRC)
    dest_unit = os.path.join(SYSTEMD_DIR, APP_SERVICE)

    # Sanity checks — fail clearly if the repo layout isn't what we expect.
    if not os.path.isfile(binary):
        raise RuntimeError(
            f"Compiled binary not found at {binary!r}. The service expects the "
            f"'{APP_BINARY}' binary alongside this script.")
    if not os.access(binary, os.X_OK):
        log.info("Binary not executable; chmod +x %s", binary)
        os.chmod(binary, 0o755)
    if not os.path.isfile(template):
        raise RuntimeError(
            f"Service template not found at {template!r}. Place "
            f"'{APP_SERVICE_SRC}' alongside this script.")

    # Read the template and substitute the real absolute repo path for the
    # __APP_DIR__ placeholder. Done at install time because the clone dir
    # isn't known when the template is authored.
    with open(template, "r") as f:
        unit_text = f.read()
    if APP_DIR_TOKEN not in unit_text:
        log.warning("Template has no %s token — installing it as-is.", APP_DIR_TOKEN)
    unit_text = unit_text.replace(APP_DIR_TOKEN, app_dir)

    log.info("App directory : %s", app_dir)
    log.info("Binary        : %s", binary)
    log.info("Log file      : %s", os.path.join(app_dir, APP_LOG))
    log.info("Unit          : %s", dest_unit)

    # Write the resolved unit into /etc/systemd/system.
    with open(dest_unit, "w") as f:
        f.write(unit_text)
    os.chmod(dest_unit, 0o644)

    # Touch the log file so append redirection has a target with sane
    # ownership from the first start.
    log_path = os.path.join(app_dir, APP_LOG)
    if not os.path.exists(log_path):
        open(log_path, "a").close()

    # Reload systemd, enable for boot. We DON'T start it now — the final
    # reboot (Step 7) will start it cleanly after ModemManager, which is the
    # whole point of ordering it that way. Enabling is enough.
    cli("systemctl", "daemon-reload", check=True)
    cli("systemctl", "enable", APP_SERVICE, check=True)
    log.info("  Service enabled (will start on next boot, after ModemManager) ✓")

    # Show the rendered unit in the log for the record.
    log.info("Installed unit contents:")
    for line in unit_text.splitlines():
        if line.strip() and not line.strip().startswith("#"):
            log.info("  %s", line)


# ============================================================
# Step 7 — Final reset (full Pi reboot or shutdown)
# ============================================================

def final_pi_reboot(shutdown=False):
    """Power-cycle the whole device so the next boot proves end-to-end.

    Reboot (default) validates that NetworkManager autoconnects, the modem
    re-enumerates, GPS NVRAM autostart fires, and any application services
    come up cleanly — all with zero manual steps. This is the truest
    'first boot == every subsequent boot' check.

    Shutdown (--shutdown flag) is for prepare-and-ship workflows; the
    device stays off until manually powered on at the deployment site.

    NOTE: this terminates the script. The state flag MUST be written
    BEFORE this function is called (the caller does that).
    """
    action = "shutdown" if shutdown else "reboot"
    banner(f"[Step 7] Final {action} — power-cycling the Pi")

    # Bring NM connection down so the cellular session ends cleanly,
    # not via a yanked-cable event.
    cli("nmcli", "connection", "down", CONN_NAME, ok_codes=(0, 10))

    # Give logs a moment to flush.
    log.info("Flushing logs in 2s...")
    for h in log.handlers:
        try: h.flush()
        except Exception: pass
    time.sleep(2)

    if shutdown:
        log.info("Powering OFF — device will need to be powered on manually.")
        # `+0` = now. shutdown handles a graceful systemd transition.
        cli("shutdown", "-h", "+0", ok_codes=(0,))
    else:
        log.info("Rebooting NOW. After boot: check `nmcli connection show --active` "
                 "and `mmcli -m any --location-get`.")
        cli("systemctl", "reboot", ok_codes=(0,))

    # systemctl reboot/shutdown returns immediately; the kernel kills us
    # within a second or two. This sleep is just to keep the script from
    # racing ahead in the meantime.
    time.sleep(30)


# ============================================================
# Orchestration
# ============================================================

def preflight():
    if os.geteuid() != 0:
        sys.exit("Run as root (use sudo).")


def write_state_flag():
    os.makedirs(STATE_DIR, exist_ok=True)
    with open(STATE_FLAG, "w") as f:
        f.write("provisioned %s\n" % time.strftime("%Y-%m-%d %H:%M:%S"))
    log.info("State flag written: %s", STATE_FLAG)


def main():
    ap = argparse.ArgumentParser(description="One-time MC7700 provisioning.")
    ap.add_argument("--force", action="store_true",
                    help="Re-run even if state flag exists.")
    ap.add_argument("--skip-reboot", action="store_true",
                    help="Skip Step 7 (faster dev loop; no Pi power-cycle).")
    ap.add_argument("--shutdown", action="store_true",
                    help="Step 7 powers OFF the Pi instead of rebooting "
                         "(prepare-and-ship workflow). Implies the device "
                         "must be powered on manually at the deployment site.")
    args = ap.parse_args()

    setup_logging()
    preflight()

    if os.path.exists(STATE_FLAG) and not args.force:
        log.info("Already provisioned (%s). Use --force to re-run.", STATE_FLAG)
        return

    # Step 3 first — everything else needs these tools.
    banner("[Step 3] Installing required packages if missing")
    install_dependencies()

    # Need PID before we can decide flow.
    pid = lsusb_pid()
    if pid is None:
        sys.exit(f"Modem not detected over USB (no {USB_VID}:{PID_DIRECTIP} "
                 f"or {USB_VID}:{PID_QMI}). Check cabling/power.")
    log.info("Current USB composition: %s", pid)

    # Step 1 — clean reset, but ONLY when the modem is in Direct-IP and will
    # be switched to QMI anyway. If it's already in QMI, skip the reset:
    # there's a final reset (Step 7) at the end regardless, and an extra
    # up-front reset here just adds ~30s of re-enumeration + SIM settle for
    # no benefit on an already-QMI device.
    if pid == PID_DIRECTIP:
        initial_reset(pid)
        pid = lsusb_pid()  # re-check (shouldn't change)
    else:
        log.info("[Step 1] Modem already in QMI — skipping initial reset.")
        # Still give the SIM a moment in case the modem was just powered on.
        post_reset_settle("pre-provision settle (already QMI)")

    # Open AT port appropriate to current composition for Step 4a + Step 2.
    if pid == PID_DIRECTIP:
        at = probe_at_port(AT_PORT_DIRECTIP, AT_PORT_DIRECTIP_FALLBACK)
    else:
        at = probe_at_port(AT_PORT_QMI, AT_PORT_QMI_FALLBACK)

    try:
        provision_via_at(at)             # Step 4a
        if pid == PID_DIRECTIP:
            switch_to_qmi(at)            # Step 2 (closes session)
        else:
            log.info("Modem already in QMI; no composition switch needed.")
    finally:
        try: at.close()
        except Exception: pass

    # Step 4b/c — services + NM profile.
    ensure_services()
    idx = wait_for_modemmanager()
    log.info("Modem identity:")
    log_modem_identity(idx)
    create_nm_connection()

    # Step 5 — bring up + cellular-bound verify.
    bring_up_and_test()

    # Step 6 — GPS enable (after data path is up so SUPL fetch works).
    enable_gps_mm(idx)

    # Step 6b — install + enable the application service so it autostarts
    # on every boot, ordered after ModemManager.
    install_app_service()

    # Provisioning is functionally complete at this point — write the state
    # flag now, BEFORE the reboot kills our process. Otherwise a re-run after
    # boot would (incorrectly) think this script never ran successfully.
    write_state_flag()
    banner("✓ Provisioning complete — data autoconnects on every boot")
    log.info("Read GPS in production with:  mmcli -m any --location-get")

    # Step 7 — power-cycle the Pi (or shutdown for ship-prep).
    if args.skip_reboot:
        log.info("Skipping Step 7 (Pi power-cycle) due to --skip-reboot.")
        return

    final_pi_reboot(shutdown=args.shutdown)
    # If we somehow get here, the systemd action didn't take effect.
    log.error("Reboot/shutdown command returned but the system is still up. "
              "Check 'systemctl status'. Provisioning state was saved.")


if __name__ == "__main__":
    try:
        main()
    except KeyboardInterrupt:
        sys.exit("\nInterrupted.")
    except Exception as e:
        log.exception("FAILED: %s", e)
        sys.exit(1)