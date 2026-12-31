# Go SSH Tunnel Manager

A lightweight local web dashboard for managing multiple SSH **local port-forwarding** tunnels.

## Features
- Add, edit, delete and save multiple tunnel definitions.
- Start and stop each tunnel independently.
- Test SSH authentication and host-key verification.
- Live status refresh every five seconds.
- JSON configuration stored in the operating system user config directory.
- Runs as a standalone background process or a systemd service.

## Requirements
- Go 1.22+
- SSH private key usable by the account running the manager.
- A `known_hosts` file containing the SSH server host key.

## Build and run

```bash
go mod tidy
go build -o tunnel-manager .
./tunnel-manager
```

Open **http://127.0.0.1:8787**.

The default listener is localhost-only. To change it, set `TUNNEL_MANAGER_ADDR`, for example:

```bash
TUNNEL_MANAGER_ADDR=127.0.0.1:8788 ./tunnel-manager
```

Do not bind to `0.0.0.0` or expose this dashboard to an untrusted network: the dashboard currently has no user login or TLS.

## Example connection

To reach PostgreSQL on a server through a bastion:

- SSH host: `bastion.example.com`
- SSH port: `22`
- SSH user: `ubuntu`
- Private key: `/home/ubuntu/.ssh/id_ed25519`
- Known hosts: `/home/ubuntu/.ssh/known_hosts`
- Local address: `127.0.0.1`
- Local port: `5433`
- Remote host: `127.0.0.1`
- Remote port: `5432`

After activating, connect your database client to `127.0.0.1:5433`.

The remote destination is resolved/reached from the SSH server's network namespace. Set `Remote host` to the database's reachable private IP when the database is not on the SSH server itself.

## Host key setup

Use your normal trusted process to obtain and verify the server host key, then add it to `known_hosts`. The application deliberately uses strict known-host verification; it does not automatically trust unknown SSH hosts.

## Run in background with systemd (Linux)

Build and install the binary at a stable path, then create `/etc/systemd/system/ssh-tunnel-manager.service`:

```ini
[Unit]
Description=Go SSH Tunnel Manager
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=YOUR_LINUX_USER
WorkingDirectory=/opt/ssh-tunnel-manager
ExecStart=/opt/ssh-tunnel-manager/tunnel-manager
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
```

Then run:

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now ssh-tunnel-manager
sudo systemctl status ssh-tunnel-manager
```

**Impact:** these commands create/enable/start a system service and make it start at boot. `daemon-reload` reloads systemd unit definitions; it does not restart the machine. Replace `YOUR_LINUX_USER` and paths before use.

## Configuration and security
- Saved connections are stored in the OS config directory under `go-ssh-tunnel-manager/connections.json`.
- Private key contents are never copied into the application configuration; only the key file path is saved.
- Keep the configuration directory and SSH private keys accessible only to the intended OS user.
- The dashboard binds to `127.0.0.1:8787` by default and has no built-in authentication.
- This version implements SSH local forwarding (`ssh -L` style). Remote (`-R`) and dynamic SOCKS (`-D`) forwarding are not included.
- Stopping the manager process closes all active tunnels. Saved definitions remain available after restart; tunnels must be activated again from the dashboard.
