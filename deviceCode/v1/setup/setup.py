#!/usr/bin/env python3
"""
provision_modem.py — One-time production provisioning for a Sierra Wireless
MC7700 (LTE-capable variant) on a Raspberry Pi running Debian 13 (Trixie).

What this script does, ONCE, on a fresh device:
  Phase 1  (AT, while modem is in Direct-IP / PID 68a3 composition)
    - verbose errors, SIM-ready check, automatic operator selection (COPS=0)
    - lock band group to "North America" (AT!BAND=07), RAT = automatic
    - define the PDP context with the APN
    - configure GPS in NVRAM: enable engine, SUPL server, MS-Based A-GPS
      autostart at a power-conscious fix rate (persists across reboots)
    - switch USB composition to QMI (AT!UDPID=68a2) and reset the modem
  Phase 2  (after re-enumeration, modem is now QMI / PID 68a2)
    - make sure ModemManager + NetworkManager are running (and dhcpcd is not)
    - wait for ModemManager to detect the modem
    - create a NetworkManager 'gsm' connection: IPv4-only, roaming allowed,
      autoconnect forever  --> this is the part that makes data come up by
      itself on every boot, with no further scripting
    - enable GPS (NMEA + MS-Based A-GPS) through ModemManager
    - bring the connection up and verify connectivity

It is IDEMPOTENT: a state flag prevents accidental re-runs, and it detects the
current USB composition so re-running on an already-QMI device just (re)creates
the NetworkManager profile. Use --force to ignore the state flag.

Run once, manually, as root:
    sudo apt install -y python3-serial modemmanager network-manager libmbim-utils
    sudo python3 provision_modem.py

GPS NOTE (read me): the modem's GPS *engine* autostarts on every boot from the
NVRAM settings written here, so no per-boot scripting is needed for that. To
READ position data in production, use ModemManager:
    mmcli -m any --location-get
Do NOT also read raw NMEA from the NMEA tty while ModemManager has GPS enabled —
the two consumers will fight over the port. (The old `$GPS_START`-to-ttyUSB1
trick is a per-boot, non-persistent hack that is unnecessary on the MM path.)
"""

import argparse
import logging
import os
import re
import shutil
import subprocess
import sys
import time

# ---------------------------------------------------------------------------
# CONSTANTS — edit these for your deployment
# ---------------------------------------------------------------------------

# Device paths (hardcoded as requested).
# AT port BEFORE the QMI switch (Direct-IP / 68a3 composition).
#   You specified ttyUSB3. NOTE: in our earlier session AT actually answered on
#   ttyUSB2 in Direct-IP mode. The probe step tries this port first and falls
#   back to AT_PORT_DIRECTIP_FALLBACK if it does not respond, logging which one
#   it used. Adjust if your unit differs.
AT_PORT_DIRECTIP = "/dev/ttyUSB3"
AT_PORT_DIRECTIP_FALLBACK = "/dev/ttyUSB2"
# AT port AFTER the QMI switch (68a2 composition).
AT_PORT_QMI = "/dev/ttyUSB2"
# QMI control device (present only in QMI composition).
QMI_DEV = "/dev/cdc-wdm0"

# USB identifiers.
USB_VID = "1199"
PID_DIRECTIP = "68a3"
PID_QMI = "68a2"

# Cellular.
APN = "OSC"                      # carrier APN
BAND_INDEX = "07"                # AT!BAND index: 07 = North America (LTE B4/B17 + 3G/2G fallback)
SELRAT_INDEX = "00"              # AT!SELRAT index: 00 = Automatic (prefer LTE, allow fallback)
CND_PASSWORD = "A710"            # AT!ENTERCND engineering unlock password

# GPS.
GPS_ENABLE = True
SUPL_SERVER = "supl.google.com:7275"
GPS_FIX_RATE_SEC = 5             # power-conscious; raise to 10 to save more power
# AT!GPSAUTOSTART = <enable>,<fixtype>,<maxtime>,<maxdist>,<fixrate>
#   fixtype 2 = MS-Based A-GPS; maxdist large => time-driven only.
GPS_AUTOSTART = f"1,2,255,1000000,{GPS_FIX_RATE_SEC}"

# NetworkManager.
CONN_NAME = "mc7700"

# Bookkeeping.
STATE_DIR = "/var/lib/lte-provision"
STATE_FLAG = os.path.join(STATE_DIR, "provisioned")
LOG_FILE = "/var/log/lte-provision.log"

# Timeouts (seconds).
REENUM_TIMEOUT = 90              # wait for modem to come back after AT!RESET
MM_DETECT_TIMEOUT = 120          # wait for ModemManager to see the modem
CONNECT_TIMEOUT = 90             # wait for nmcli connection up

# ---------------------------------------------------------------------------
# Logging
# ---------------------------------------------------------------------------

log = logging.getLogger("provision")


def setup_logging():
    log.setLevel(logging.DEBUG)
    fmt = logging.Formatter("%(asctime)s %(levelname)-7s %(message)s", "%H:%M:%S")
    sh = logging.StreamHandler(sys.stdout)
    sh.setFormatter(fmt)
    log.addHandler(sh)
    try:
        fh = logging.FileHandler(LOG_FILE)
        fh.setFormatter(fmt)
        log.addHandler(fh)
    except OSError:
        log.warning("Could not open %s for logging (continuing).", LOG_FILE)


# ---------------------------------------------------------------------------
# Subprocess helper
# ---------------------------------------------------------------------------

def run(cmd, check=False, timeout=60):
    """Run a command (list). Returns CompletedProcess. Logs failures."""
    log.debug("$ %s", " ".join(cmd))
    try:
        p = subprocess.run(cmd, capture_output=True, text=True, timeout=timeout)
    except subprocess.TimeoutExpired:
        log.error("Command timed out: %s", " ".join(cmd))
        raise
    if p.stdout.strip():
        log.debug("  stdout: %s", p.stdout.strip())
    if p.returncode != 0 and p.stderr.strip():
        log.debug("  stderr: %s", p.stderr.strip())
    if check and p.returncode != 0:
        raise RuntimeError(f"Command failed ({p.returncode}): {' '.join(cmd)}\n{p.stderr}")
    return p


# ---------------------------------------------------------------------------
# AT command helper (uses pyserial)
# ---------------------------------------------------------------------------

try:
    import serial  # pyserial
except ImportError:
    serial = None


class AT:
    """Minimal AT command session over a serial tty."""

    def __init__(self, port, baud=115200):
        if serial is None:
            raise RuntimeError(
                "pyserial is not installed. Run: sudo apt install -y python3-serial"
            )
        self.port = port
        self.ser = serial.Serial(port, baud, timeout=1)

    def close(self):
        try:
            self.ser.close()
        except Exception:
            pass

    def cmd(self, command, wait=3.0, required=True):
        """Send one AT command, collect the response, return the text.

        If required=True, raises unless 'OK' is seen (treats ERROR as failure).
        """
        self.ser.reset_input_buffer()
        self.ser.write((command + "\r\n").encode())
        deadline = time.time() + wait
        buf = ""
        while time.time() < deadline:
            chunk = self.ser.read(256).decode(errors="ignore")
            if chunk:
                buf += chunk
                if re.search(r"\b(OK|ERROR)\b", buf) or "+CME ERROR" in buf or "+CMS ERROR" in buf:
                    break
            else:
                time.sleep(0.05)
        resp = buf.strip()
        log.debug("AT> %s\nAT< %s", command, resp)
        if required and "OK" not in resp:
            raise RuntimeError(f"AT command not OK: {command!r} -> {resp!r}")
        return resp

    def send_noreply(self, command):
        """Send a command that may not return a response (e.g. AT!RESET)."""
        self.ser.write((command + "\r\n").encode())
        time.sleep(0.5)


# ---------------------------------------------------------------------------
# USB / device detection
# ---------------------------------------------------------------------------

def current_pid():
    """Return '68a2', '68a3', or None based on lsusb."""
    out = run(["lsusb"]).stdout.lower()
    if f"{USB_VID}:{PID_QMI}" in out:
        return PID_QMI
    if f"{USB_VID}:{PID_DIRECTIP}" in out:
        return PID_DIRECTIP
    return None


def probe_at_port():
    """Find a Direct-IP AT port that answers 'AT' with OK. Returns an open AT."""
    for port in (AT_PORT_DIRECTIP, AT_PORT_DIRECTIP_FALLBACK):
        if not os.path.exists(port):
            log.debug("Port %s does not exist, skipping.", port)
            continue
        try:
            at = AT(port)
            resp = at.cmd("AT", wait=2.0, required=False)
            if "OK" in resp:
                if port != AT_PORT_DIRECTIP:
                    log.warning(
                        "AT responded on %s, NOT the configured %s. "
                        "Consider updating AT_PORT_DIRECTIP.", port, AT_PORT_DIRECTIP)
                log.info("Direct-IP AT port: %s", port)
                return at
            at.close()
        except Exception as e:
            log.debug("Probe of %s failed: %s", port, e)
    raise RuntimeError(
        "No AT port responded. Check the modem is connected and the port "
        "constants. Tried: %s, %s" % (AT_PORT_DIRECTIP, AT_PORT_DIRECTIP_FALLBACK))


def wait_for_qmi(timeout=REENUM_TIMEOUT):
    """Block until modem re-enumerates as QMI (68a2) with cdc-wdm0 present."""
    log.info("Waiting for modem to re-enumerate as QMI (up to %ds)...", timeout)
    deadline = time.time() + timeout
    while time.time() < deadline:
        if current_pid() == PID_QMI and os.path.exists(QMI_DEV) and os.path.exists(AT_PORT_QMI):
            log.info("Modem is now in QMI composition (%s present).", QMI_DEV)
            time.sleep(2)  # settle
            return
        time.sleep(2)
    raise TimeoutError("Modem did not return in QMI mode within timeout.")


# ---------------------------------------------------------------------------
# Phase 1 — AT provisioning in Direct-IP composition
# ---------------------------------------------------------------------------

def phase1_provision_and_switch():
    at = probe_at_port()
    try:
        log.info("Setting verbose error reporting (CMEE=2).")
        at.cmd("AT+CMEE=2")

        log.info("Checking SIM status.")
        cpin = at.cmd("AT+CPIN?", required=False)
        if "READY" not in cpin:
            raise RuntimeError(
                f"SIM not ready (expected +CPIN: READY). Got: {cpin!r}. "
                "If the SIM has a PIN, disable it or add PIN handling.")
        log.info("SIM is READY.")

        log.info("Setting automatic operator selection (COPS=0).")
        at.cmd("AT+COPS=0", wait=8.0, required=False)  # may take a few seconds

        log.info("Unlocking engineering commands (ENTERCND).")
        at.cmd(f'AT!ENTERCND="{CND_PASSWORD}"')

        log.info("Locking band group to index %s (North America).", BAND_INDEX)
        at.cmd(f"AT!BAND={BAND_INDEX}")

        log.info("Setting RAT selection to index %s (Automatic).", SELRAT_INDEX)
        at.cmd(f"AT!SELRAT={SELRAT_INDEX}", required=False)

        log.info("Defining PDP context 1 with APN %r (IPv4).", APN)
        at.cmd(f'AT+CGDCONT=1,"IP","{APN}"')

        if GPS_ENABLE:
            log.info("Configuring GPS NVRAM (engine, SUPL, MS-Based autostart).")
            at.cmd('AT!CUSTOM="GPSENABLE",1', required=False)
            at.cmd(f'AT!GPSSUPLURL="{SUPL_SERVER}"', required=False)
            at.cmd(f"AT!GPSAUTOSTART={GPS_AUTOSTART}", required=False)

        log.info("Operational status (for the record):")
        gstatus = at.cmd("AT!GSTATUS?", required=False)
        for line in gstatus.splitlines():
            if line.strip() and line.strip() != "OK":
                log.info("  %s", line.strip())

        log.info("Switching USB composition to QMI (AT!UDPID=%s) and resetting.", PID_QMI)
        at.cmd(f"AT!UDPID={PID_QMI}")
        at.send_noreply("AT!RESET")
    finally:
        at.close()

    # The serial ports vanish on reset; wait for QMI to come back.
    time.sleep(5)
    wait_for_qmi()


def verify_qmi_registration():
    """Quick AT sanity check on the QMI-side AT port (optional, best-effort)."""
    if not os.path.exists(AT_PORT_QMI):
        return
    try:
        at = AT(AT_PORT_QMI)
        at.cmd("AT", required=False)
        at.cmd(f'AT!ENTERCND="{CND_PASSWORD}"', required=False)
        gstatus = at.cmd("AT!GSTATUS?", required=False)
        for line in gstatus.splitlines():
            s = line.strip()
            if s and ("EMM" in s or "System mode" in s or "RSRP" in s):
                log.info("  %s", s)
        at.close()
    except Exception as e:
        log.debug("Post-switch AT verify skipped: %s", e)


# ---------------------------------------------------------------------------
# Phase 2 — ModemManager + NetworkManager
# ---------------------------------------------------------------------------

def ensure_services():
    # Disable the old manual QMI stack from the dev setup, if present, so it
    # cannot grab cdc-wdm0 and fight ModemManager.
    for svc in ("qmi-connect.service", "qmi-connect-watchdog.service"):
        run(["systemctl", "stop", svc])
        run(["systemctl", "disable", svc])

    # dhcpcd conflicts with NetworkManager; disable it if active.
    if run(["systemctl", "is-active", "dhcpcd"]).stdout.strip() == "active":
        log.info("Disabling dhcpcd (conflicts with NetworkManager).")
        run(["systemctl", "disable", "--now", "dhcpcd"])

    log.info("Enabling ModemManager and NetworkManager.")
    run(["systemctl", "enable", "--now", "ModemManager"])
    run(["systemctl", "enable", "--now", "NetworkManager"])


def wait_for_modemmanager():
    log.info("Waiting for ModemManager to detect the modem (up to %ds)...", MM_DETECT_TIMEOUT)
    deadline = time.time() + MM_DETECT_TIMEOUT
    while time.time() < deadline:
        out = run(["mmcli", "-L"]).stdout
        m = re.search(r"/Modem/(\d+)", out)
        if m:
            idx = m.group(1)
            log.info("ModemManager sees modem index %s.", idx)
            return idx
        time.sleep(4)
    raise TimeoutError("ModemManager did not detect the modem in time. "
                       "Check: journalctl -u ModemManager -b")


def create_nm_connection():
    log.info("Creating NetworkManager connection %r.", CONN_NAME)
    # Idempotent: remove any existing profile with this name first.
    run(["nmcli", "connection", "delete", CONN_NAME])
    run([
        "nmcli", "connection", "add",
        "type", "gsm",
        "con-name", CONN_NAME,
        "ifname", "*",
        "apn", APN,
        "gsm.ip-type", "ipv4",          # IPv4-only PDP (avoids dual-stack PolicyMismatch)
        "gsm.home-only", "no",          # allow roaming
        "ipv4.method", "auto",
        "ipv6.method", "disabled",
        "connection.autoconnect", "yes",
        "connection.autoconnect-retries", "0",  # retry forever
    ], check=True)


def enable_gps_mm(idx):
    if not GPS_ENABLE:
        return
    log.info("Enabling GPS via ModemManager (NMEA + MS-Based A-GPS).")
    run(["mmcli", "-m", idx, "--location-enable-agps-msb", "--location-enable-nmea"])
    run(["mmcli", "-m", idx, f"--location-set-supl-server={SUPL_SERVER}"])
    status = run(["mmcli", "-m", idx, "--location-status"]).stdout
    log.debug("Location status:\n%s", status)


def bring_up_and_test():
    log.info("Bringing up connection %r.", CONN_NAME)
    run(["nmcli", "connection", "up", CONN_NAME], check=True, timeout=CONNECT_TIMEOUT)

    # Find the WWAN interface this connection bound to, then test through it.
    iface = run(["nmcli", "-g", "GENERAL.IP-IFACE", "connection", "show", CONN_NAME]).stdout.strip()
    log.info("Connection is up on interface: %s", iface or "(unknown)")

    ping_cmd = ["ping", "-c", "3", "-W", "5"]
    if iface:
        ping_cmd += ["-I", iface]
    ping_cmd.append("1.1.1.1")
    p = run(ping_cmd)
    if p.returncode == 0:
        log.info("Connectivity test PASSED (ping 1.1.1.1).")
    else:
        log.warning("Connectivity test did not pass. The profile is created and "
                    "set to autoconnect; check signal/APN. Output:\n%s", p.stdout)


# ---------------------------------------------------------------------------
# Orchestration
# ---------------------------------------------------------------------------

def preflight():
    if os.geteuid() != 0:
        sys.exit("This script must be run as root (use sudo).")
    missing = [t for t in ("lsusb", "nmcli", "mmcli", "systemctl") if not shutil.which(t)]
    if missing:
        sys.exit("Missing required tools: %s\n"
                 "Install with: sudo apt install -y modemmanager network-manager usbutils"
                 % ", ".join(missing))
    if serial is None:
        sys.exit("pyserial not installed. Run: sudo apt install -y python3-serial")


def write_state_flag():
    os.makedirs(STATE_DIR, exist_ok=True)
    with open(STATE_FLAG, "w") as f:
        f.write("provisioned %s\n" % time.strftime("%Y-%m-%d %H:%M:%S"))
    log.info("Wrote state flag: %s", STATE_FLAG)


def main():
    ap = argparse.ArgumentParser(description="One-time MC7700 production provisioning.")
    ap.add_argument("--force", action="store_true",
                    help="Re-run even if the state flag exists.")
    args = ap.parse_args()

    setup_logging()
    preflight()

    if os.path.exists(STATE_FLAG) and not args.force:
        log.info("Already provisioned (%s). Use --force to re-run.", STATE_FLAG)
        return

    pid = current_pid()
    log.info("Current USB composition: %s", pid or "unknown")

    if pid == PID_DIRECTIP:
        log.info("=== Phase 1: AT provisioning + switch to QMI ===")
        phase1_provision_and_switch()
        verify_qmi_registration()
    elif pid == PID_QMI:
        log.info("Modem is already in QMI mode; skipping Phase 1 "
                 "(NVRAM/band/GPS assumed already set). Configuring MM/NM only.")
    else:
        sys.exit("Modem not detected over USB (no %s:%s or %s:%s). "
                 "Check cabling/power." % (USB_VID, PID_DIRECTIP, USB_VID, PID_QMI))

    log.info("=== Phase 2: ModemManager + NetworkManager ===")
    ensure_services()
    idx = wait_for_modemmanager()
    create_nm_connection()
    enable_gps_mm(idx)
    bring_up_and_test()

    write_state_flag()
    log.info("Provisioning complete. Data will autoconnect on every boot.")
    log.info("Read GPS in production with:  mmcli -m any --location-get")


if __name__ == "__main__":
    try:
        main()
    except KeyboardInterrupt:
        sys.exit("\nInterrupted.")
    except Exception as e:
        log.error("FAILED: %s", e)
        sys.exit(1)
