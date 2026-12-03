# Pulse-DS

The dedicated-server edition of Pulse.  
Keeps the Pulse backend and data format, adds full hardware collection with health evaluation, and presents it the way operators expect.

## In short

- Repository: `xhhcn/Pulse-DS`
- Docker image: `xhh1128/pulse-ds`
- Data: an existing `metrics.db` works unchanged
- Client: use the client from this repository (it collects hardware) on Linux (kernel 3.2+), macOS 12+ and Windows 10 / Server 2016+; an upstream Pulse client still connects, but reports no hardware
- Coexists with Pulse: defaults are port `8018`, `/opt/pulse-ds` and the services `pulse-ds-server` / `pulse-ds-client`, so nothing overlaps with Pulse's `8008` / `/opt/pulse` / `pulse-server` on the same host

## What is collected

- Processor, memory (per DIMM, ECC), disks (SMART, temperature, life, bad sectors), filesystems, RAID, NIC links, GPUs, sensors, BMC/IPMI, board and BIOS
- The server classifies each host as OK / Warning / Critical with concrete issues: SMART failure, degraded RAID, uncorrectable ECC errors, link down, stopped fans, PSU failure, overheating, pending reboot and more
- The public view is masked automatically: serials, kernel, BIOS, board and DIMM part numbers are admin-only
- Proxmox VE / PBS hosts are measured as hosts: the OS shows as Proxmox, the ZFS ARC does not count as used memory, ZFS pools and LVM-thin pools count once each, zvols, Ceph mappings and LXC subvolumes are not the host's disks, bridges and guest interfaces do not double the traffic, and a degraded or resilvering ZFS pool shows in the health check; inside LXC or Docker the agent reports only the container's own figures

## Quick install (server)

### Option 1: one-line install (recommended)

```bash
curl -fsSL https://raw.githubusercontent.com/xhhcn/Pulse-DS/main/install-pulse-ds-server.sh | sudo bash
```

Then open:

```text
http://YOUR_IP:8018
```

### Option 2: Docker Compose

```bash
mkdir pulse && cd pulse
curl -sSL https://raw.githubusercontent.com/xhhcn/Pulse-DS/main/docker-compose.yaml -o docker-compose.yaml
docker compose up -d
```

## Migrating from Pulse

Pulse-DS installs under its own directory and service names and never touches an existing Pulse. Install Pulse-DS as above, then migrate the old data live (the old server may be on the same host):

```bash
sudo pulse-ds-migrate --from http://127.0.0.1:8008
```

Stop the old Pulse afterwards and reinstall the clients with the commands below to get hardware data.

**Updating Pulse-DS** (use `arm64` instead of `amd64` on ARM):

```bash
sudo systemctl stop pulse-ds-server
sudo wget https://github.com/xhhcn/Pulse-DS/releases/latest/download/pulse-server-standalone-linux-amd64 -O /opt/pulse-ds/pulse-ds-server
sudo chmod +x /opt/pulse-ds/pulse-ds-server
sudo systemctl start pulse-ds-server
```

## Client install

Add the system in `/admin` first: its install commands open right after adding (and later from the row's install-command button), with the ID and secret filled in, ready to copy.

Linux / macOS:

```bash
curl -sSL https://raw.githubusercontent.com/xhhcn/Pulse-DS/main/client/install.sh | sudo bash -s -- \
  --id <ID> --server <SERVER_URL> --secret <SECRET>
```

Windows (PowerShell as Administrator):

```powershell
powershell -ExecutionPolicy Bypass -Command "& { $env:AgentId='<ID>'; $env:ServerBase='<SERVER_URL>'; $env:Secret='<SECRET>'; irm https://raw.githubusercontent.com/xhhcn/Pulse-DS/main/client/install.ps1 | iex }"
```

The client is push-only and opens no port by default. The installer also installs `smartmontools` (SMART health, temperature, life) and, when a BMC is detected, `ipmitool` (fans, PSUs, voltages): apt / dnf / yum / zypper / apk / pacman on Linux, Homebrew on macOS; pass `--no-tools` to skip. `nvidia-smi` ships with the GPU driver. Missing tools leave their fields empty without affecting the rest.

## Upgrading

- Docker: pull the new image and recreate the container
- Binary: download the latest `pulse-server-standalone-*` over `/opt/pulse-ds/pulse-ds-server`; running the one-line installer again also works, keeps the data and adds a systemd sandbox to the service
- Clients: self-update daily by default

> A client installed with v1.0.14 or earlier gets only the new program from its self-update. Run its install command (copy it from the admin page) once more: on Linux the secret moves from the unit file to the root-only `/etc/pulse-ds-client.env`; on macOS smartctl is copied to `/opt/pulse-ds/bin`. The new agent will not run a Homebrew program that a non-root user can change while it runs as root, so without the reinstall a Mac's SMART data stays empty.

## Uninstall

### Server, program only (keeps the data)

```bash
sudo systemctl stop pulse-ds-server && sudo systemctl disable pulse-ds-server && \
sudo rm -f /usr/local/bin/pulse-ds-migrate /usr/local/bin/pulse-ds-backup /usr/local/bin/pulse-ds-restore && \
sudo rm -f /opt/pulse-ds/pulse-ds-server /etc/systemd/system/pulse-ds-server.service && \
sudo rm -rf /opt/pulse-ds/scripts && \
sudo systemctl daemon-reload
```

### Server, everything (deletes all data, irreversible)

```bash
sudo systemctl stop pulse-ds-server && sudo systemctl disable pulse-ds-server && \
sudo rm -f /usr/local/bin/pulse-ds-migrate /usr/local/bin/pulse-ds-backup /usr/local/bin/pulse-ds-restore && \
sudo rm -f /opt/pulse-ds/pulse-ds-server /etc/systemd/system/pulse-ds-server.service && \
sudo rm -rf /opt/pulse-ds/scripts /opt/pulse-ds/data && \
sudo rmdir /opt/pulse-ds 2>/dev/null; sudo systemctl daemon-reload
```

> The final `rmdir` removes `/opt/pulse-ds` only when it is empty, so a client installed on the same host keeps its files.

### Client

Clients self-update daily by default; these commands remove the update job as well and are safe to run even if it was disabled.

Linux (systemd):

```bash
sudo systemctl stop pulse-ds-client pulse-ds-client-update.timer 2>/dev/null; \
sudo systemctl disable pulse-ds-client pulse-ds-client-update.timer 2>/dev/null; \
sudo rm -f /opt/pulse-ds/probe-client /opt/pulse-ds/update.sh /etc/pulse-ds-client.env \
  /etc/systemd/system/pulse-ds-client.service \
  /etc/systemd/system/pulse-ds-client-update.service \
  /etc/systemd/system/pulse-ds-client-update.timer && \
sudo systemctl daemon-reload
```

macOS (launchd):

```bash
sudo launchctl bootout system/com.pulse-ds.client 2>/dev/null; \
sudo launchctl bootout system/com.pulse-ds.client.update 2>/dev/null; \
sudo rm -rf /opt/pulse-ds /Library/LaunchDaemons/com.pulse-ds.client.plist \
  /Library/LaunchDaemons/com.pulse-ds.client.update.plist /var/log/pulse-ds-client*.log
```

Windows (PowerShell as Administrator):

```powershell
Stop-ScheduledTask -TaskName 'PulseDSClient' -ErrorAction SilentlyContinue; Unregister-ScheduledTask -TaskName 'PulseDSClient' -Confirm:$false -ErrorAction SilentlyContinue; Remove-NetFirewallRule -DisplayName 'Pulse-DS Monitoring Client*' -ErrorAction SilentlyContinue; Remove-Item -Path "$env:ProgramFiles\Pulse-DS" -Recurse -Force -ErrorAction SilentlyContinue
```

> On Linux only the client files are removed and `/opt/pulse-ds` is kept, because the same machine may also run the server.

## Production notes

- **HTTPS**: hardware inventories, secrets and admin logins all travel over this link. Set `TLS_CERT` / `TLS_KEY` in `pulse-ds-server.service` to serve HTTPS directly, or terminate TLS at a reverse proxy.
- **Public dashboards**: the public view is masked; if the dashboard is reachable by anyone, also enable privacy mode to hide IPs and locations.
- **A backup is a key ring**: `metrics.db` holds the admin password hash and every secret. Treat it as the production database; `pulse-ds-backup` / `pulse-ds-migrate` take hot backups and migrate.
- **Reverse proxy / CDN**: set `TRUSTED_PROXIES` (comma-separated IPs or CIDRs), otherwise login rate limits and SSE caps count per proxy address.
- **Docker**: `docker-compose.yaml` sets a 45 s graceful stop; do not shorten it.
- **Health check**: `/healthz` answers 503 while agent data cannot be written to the database (a full or read-only disk), so Docker shows the container as unhealthy; the reason is in the server log.
- **A damaged database**: the server renames it to `metrics.db.corrupt-<time>` and carries on with an empty one. Restoring a backup with `pulse-ds-restore` is best; to set a new admin password instead you need the one-time setup code from the server's start-up log (`journalctl -u pulse-ds-server` or `docker logs`), also kept in `setup-code.txt` in the data directory.

## Releases

- Releases: [https://github.com/xhhcn/Pulse-DS/releases](https://github.com/xhhcn/Pulse-DS/releases)
- Docker Hub: [https://hub.docker.com/r/xhh1128/pulse-ds](https://hub.docker.com/r/xhh1128/pulse-ds)

---

Sponsored by [DokiDoki CDN](https://www.dooki.cloud)
