# Sensor Logger (Raspberry Pi → Backend → Grafana)

This project collects environmental + GPS + device health metrics on a Raspberry Pi and ships them to either:
- **DeviceCode V1 (stable):** Google Sheet (via Google Form submission)
- **DeviceCode V2:** Self-hosted backend (REST API → Postgres → Grafana)

---

## Architecture

**V1 (stable)**
Raspberry Pi → (POST) Google Form → Google Sheet

**V2 (backend)**
Raspberry Pi → (POST JSON) Backend API (`/ingest`) → Postgres (`jsonb`) → Grafana dashboards

---

## Repository layout

```

.
├─ deviceCode/
│  ├─ V1/
│  │  ├─ config.yaml
│  │  └─ *.service
│  └─ V2/
│     ├─ config.yaml   # includes backend server address
│     └─ *.service
└─ backend/
├─ docker-compose.yml
├─ api/             # Go REST API (ingest endpoint)
├─ db/init/         # SQL init scripts (table/index creation)
└─ grafana/         # provisioning (optional); dashboards are manual

````

---

## Device code overview (how it works)

The Raspberry Pi app runs on a timer (`sendRateSecond`) and, each tick:

1. Reads sensors concurrently:
   - DHT (temperature + humidity)
   - PMS particulate sensor (PM readings)
   - GPS (position/fix/sats)
2. Reads system + network snapshot:
   - CPU %, CPU temp, load averages
   - Memory, uptime
   - Local + public IP
3. Builds **one JSON record** per tick (single compact “log line”)
4. Sends it:
   - **V1:** to Google Forms (ends up in Google Sheet)
   - **V2:** to the backend API `/ingest` (stored in Postgres)

### Modularity (adding/changing sensors)
The device code is designed to be modular: each sensor has its own reader/builder (connection setup + read logic).
To add a new sensor or change an existing one, you typically only need to update the sensor’s connection builder/reader
and then include its output in the assembled JSON record.

---

## DeviceCode V1 (stable: Google Sheet)

### When to use
Use V1 if you want the simplest “works now” pipeline using Google Sheets.

### Configuration
Its already configed, so dont touch it unless you really know what you want to do.
Edit:
- `deviceCode/V1/config.yaml`

### Autostart on Raspberry Pi (systemd)
V1 includes a `*.service` file. Install it like this:

```bash
# Copy your service file
sudo cp deviceCode/V1/app.service /etc/systemd/system/

# Reload + enable + start
sudo systemctl daemon-reload
sudo systemctl enable app.service
sudo systemctl start app.service

# Check status / logs
sudo systemctl status app.service
journalctl -u app.service -f
````

---

## DeviceCode V2 (backend: REST API)

### When to use

Use V2 if you want your own database + Grafana visualization stack.

### Configuration

Edit:

* `deviceCode/V2/config.yaml`

V2 config is the same as V1 **plus** an extra field for the backend server address, for example:

```yaml
apiIngestURL: "http://<YOUR_BACKEND_PUBLIC_IP_OR_DOMAIN>:8080/ingest"
```

✅ **Important:** After you deploy the backend, paste the backend machine’s **public IP address or domain** here.

### Autostart on Raspberry Pi (systemd)

Same as V1: install the V2 `*.service` file under `/etc/systemd/system/` and `enable` it.

---

## Backend (Dockerized)

Everything in `backend/` is dockerized. You’ll need a Linux machine that can run Docker.

### Prerequisites

* Docker + Docker Compose plugin installed
* Open ports (recommended):

    * `8080` (API)
    * `3000` (Grafana)
    * `5432` (Postgres) — optional to expose publicly; usually keep private

### Start the backend

```bash
cd backend
docker compose up -d --build
```

This starts:

* Postgres (database)
* API (REST ingest service)
* Grafana (dashboard/visualization UI)

### Database initialization

If you use `backend/db/init/`, Postgres will automatically run `.sql` scripts in there on first startup (fresh volume).
That’s where the `sensor_log` table/indexes should be created.

---

## Grafana setup (manual dashboards)

Grafana is running at:

* `http://<YOUR_BACKEND_PUBLIC_IP_OR_DOMAIN>:3000`

Login with the credentials configured in `docker-compose.yml`.

### Add Postgres datasource

1. In Grafana: **Connections → Add new connection**
2. Search: **PostgreSQL**
3. Configure host/user/password/db (from docker-compose)

### Create dashboards

Dashboards/visualizations are created manually based on your needs.
Typical first panels:

* PM2.5 / PM10 over time
* Temperature & humidity over time
* CPU temperature, load averages, memory usage
* GPS fix quality / satellites count
* “Errors” occurrences

---

## Quick test (API ingest)

From the backend server (or any machine that can reach it):

```bash
curl -X POST "http://<YOUR_BACKEND_PUBLIC_IP_OR_DOMAIN>:8080/ingest" \
  -H "Content-Type: application/json" \
  -d '{"ts":"2025-12-16T12:34:56Z","pm":{"PM2_5_CF1":12},"sys":{"cpu_pct":3.2}}'
```

If it returns an ID (or HTTP 200/201), the payload is stored.

---

## Common troubleshooting

### Device can’t send to backend

* Check V2 `backendServerAddress` is reachable from the Pi
* Confirm firewall/security group allows inbound `8080`
* Confirm API container is running: `docker ps`
* Check API logs: `docker logs sensors-api -f`

### Grafana can’t connect to Postgres

* In Grafana datasource config, the host should usually be the Docker service name (e.g., `postgres:5432`) **if configured inside the same compose network**
* Verify Postgres is healthy: `docker ps`, `docker logs sensors-postgres`

### Service isn’t auto-starting on Pi

* Ensure `daemon-reload` was run after copying the service
* Check status/logs:

    * `systemctl status <service>`
    * `journalctl -u <service> -f`

---

