# Sensor Logger (Raspberry Pi → Backend → Grafana) 

This project turns a Raspberry Pi into a small “data logger” that reads sensors + device health metrics on a schedule and then sends the data to either:

- **DeviceCode V1 (stable):** Google Sheet (via Google Form submission)
- **DeviceCode V2:** Your own backend (REST API → Postgres → Grafana)

It’s designed so you can start with V1 quickly, then move to V2 when you want a proper database + dashboards.

---
## Overview

![Overview](./diagram.png)


---

## How the whole system works (the “flow”)

### What happens on the Raspberry Pi (both V1 and V2)
Every `sendRateSecond` seconds the app:
1. Reads sensors **concurrently** (so one slow sensor doesn’t block others).
2. Reads “device health” (CPU usage/temp, memory, uptime, local/public IP, etc.).
3. Builds **one JSON record** (one “log line”) that contains all readings for that moment.
4. Sends that JSON somewhere (V1 → Google, V2 → Backend).

### Where the data goes

**V1 (stable)**
```

Raspberry Pi → HTTP POST → Google Form → Google Sheet

```

**V2 (backend)**
```

Raspberry Pi → HTTP POST JSON → Backend API (/ingest) → Postgres (jsonb) → Grafana dashboards

```

In V2, the backend stores the raw JSON payload in Postgres (as `jsonb`) so you can query and visualize it later in Grafana.

---

## Repository layout

```

.
├─ deviceCode/
│  ├─ V1/
│  │  ├─ config.yaml
│  │  └─ *.service          # systemd unit to auto-run on Raspberry Pi
│  └─ V2/
│     ├─ config.yaml        # includes backend server address (apiIngestURL)
│     └─ *.service          # systemd unit to auto-run on Raspberry Pi
└─ backend/
├─ docker-compose.yml    # runs Postgres + API + Grafana
├─ api/                  # Go REST API (ingest endpoint)
├─ db/init/              # SQL init scripts (table/index creation)
└─ grafana/              # optional provisioning; dashboards are manual

````

---

## Device code (Raspberry Pi)

### What data is collected
The device app collects:
- **Environmental sensor(s):** e.g., DHT temperature + humidity
- **Particulate sensor:** PMS readings
- **GPS:** fix/lat/lon/alt/satellites (when available)
- **System snapshot:** CPU %, CPU temp, load averages, memory usage, uptime
- **Network:** local IP + public IP
- **Errors:** if any sensor read fails, the error is recorded in JSON

### Modularity (how to add/change sensors)
The code is written to be modular:
- Each sensor has its own **connection builder + reader** function.
- `main()` just orchestrates calling these readers and assembling the final JSON.

✅ In practice: to add a new sensor or swap a sensor model, you usually only edit the reader/builder for that sensor and then include its output in the JSON record.

---

## DeviceCode V1 (stable: Google Sheet)

### When to use V1
Use V1 if you want the simplest pipeline and don’t want to run your own server yet.

### Config

Everything is configured now, So just update config files if you really know what you are doing!

Edit:
- `deviceCode/V1/config.yaml`

### Auto-run on boot (systemd)
V1 includes a `*.service` file so the app starts automatically when the Pi boots.

Typical install steps:
```bash
# 1) Copy the service file into systemd’s unit folder
sudo cp deviceCode/V1/app.service /etc/systemd/system/

# 2) Tell systemd to reload unit definitions (required after changes)
sudo systemctl daemon-reload

# 3) Enable = start at boot, Start = run now
sudo systemctl enable app.service
sudo systemctl start app.service

# 4) Check status and live logs
sudo systemctl status app.service
journalctl -u app.service -f
````

Notes:

* `systemctl daemon-reload` is needed after creating/modifying unit files so systemd sees your latest changes. ([Red Hat Documentation][1])
* `systemctl enable` sets the service to start automatically at boot. ([digitalocean.com][2])

---

## DeviceCode V2 (backend: REST API)

### When to use V2

Use V2 if you want:

* Long-term storage in a database
* Dashboards & charts in Grafana
* More control over the pipeline

### Config

Edit:

* `deviceCode/V2/config.yaml`

V2 config is the same as V1 **plus** the backend ingest URL:

```yaml
apiIngestURL: "http://<YOUR_BACKEND_PUBLIC_IP_OR_DOMAIN>:8080/ingest"
```

✅ Important:

* You must paste your backend server’s **public IP address or domain** here so the Raspberry Pi can reach it.

### Auto-run on boot (systemd)

Same systemd flow as V1, but use the V2 `.service` file.

---

## Backend (Dockerized: Postgres + API + Grafana)

### What “dockerized” means (plain English)

The backend uses **Docker Compose** to run multiple services together:

* A **database** (Postgres)
* An **API server** (Go app)
* A **dashboard UI** (Grafana)

Docker Compose lets you define and run all containers with a single YAML file and one command. ([Docker Documentation][3])

### Requirements (backend machine)

* A Linux machine (VPS, server, mini PC, etc.)
* Docker + Docker Compose installed
* Network ports open (typical):

    * `8080` for the API
    * `3000` for Grafana
    * `5432` for Postgres (usually keep private; only expose if needed)

### Start the backend

From the `backend/` directory:

```bash
docker compose up -d --build
```

What this does:

* Builds the API container (from `backend/api/Dockerfile`)
* Starts Postgres, API, Grafana containers
* Keeps them running in the background (`-d`) ([Docker Documentation][4])

### Database initialization (automatic on first run)

Postgres will automatically run any `.sql` scripts placed in:

* `backend/db/init/` (mounted to `/docker-entrypoint-initdb.d`)

This only runs on **first startup** when the database volume is empty. ([hub.docker.com][5])

That’s where you create the main table (example):

* `sensor_log(ts timestamptz, payload jsonb)`

---

## Grafana setup (manual dashboards)

### Open Grafana

Visit:

* `http://<YOUR_BACKEND_PUBLIC_IP_OR_DOMAIN>:3000`

Login using the credentials from `backend/docker-compose.yml`.

### Connect Grafana to Postgres (datasource)

Grafana has a built-in PostgreSQL datasource. ([Grafana Labs][6])
To configure it, you’ll provide:

* Host / Port
* Database name
* Username / Password ([Grafana Labs][7])

### Create dashboards (manual)

This project intentionally leaves dashboards manual because requirements vary.
Common “first dashboards”:

* PM2.5 / PM10 over time
* Temperature & humidity over time
* CPU temp and CPU %
* Memory used / load averages
* GPS fix / satellites
* Errors count over time

---

## Quick test (does ingest work?)

From any machine that can reach the backend:

```bash
curl -X POST "http://<YOUR_BACKEND_PUBLIC_IP_OR_DOMAIN>:8080/ingest" \
  -H "Content-Type: application/json" \
  -d '{"ts":"2025-12-16T12:34:56Z","pm":{"PM2_5_CF1":12},"sys":{"cpu_pct":3.2}}'
```

If you get a success response (often includes an `id`), the payload should now be stored in Postgres.

---

## Step-by-step “first time setup” checklist

### A) Backend machine (server)

1. Install Docker + Docker Compose
2. `cd backend`
3. `docker compose up -d --build`
4. Open Grafana (`:3000`)
5. Add Postgres datasource + create dashboards (manual)

### B) Raspberry Pi (device)

1. Choose V1 or V2:

    * V1 → Google Sheet
    * V2 → your backend
2. Edit the correct config file:

    * V1: `deviceCode/V1/config.yaml`
    * V2: `deviceCode/V2/config.yaml` (set `apiIngestURL`!)
3. Install and enable the `.service` so it runs at boot
4. Verify logs with `journalctl -u <service> -f`

---

## Troubleshooting

### Device can’t send to backend (V2)

* Make sure `apiIngestURL` uses the **public IP/domain** of the backend server
* Confirm the backend server firewall/security group allows inbound `8080`
* Check backend container health:

    * `docker ps`
    * `docker logs sensors-api -f`

### Grafana can’t connect to Postgres

* If Grafana is running in the same Docker Compose network, the host is usually the service name:

    * `postgres:5432`
* Confirm Postgres is running:

    * `docker logs sensors-postgres -f`

### systemd service won’t start on Pi

* Run: `sudo systemctl daemon-reload` after editing/copying service files ([Red Hat Documentation][1])
* Check: `sudo systemctl status <service>`
* Logs: `journalctl -u <service> -f`

