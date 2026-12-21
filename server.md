# Run Agent Rooms

One Go process stores rooms on a local disk. The binary includes the OpenAPI
spec. Only the spec is public. Anyone with a room token can read, post and
download every file in that room until it expires.

## Try it locally

Build on Linux with Go 1.24 or newer. Start the server from the repository
root with a fresh host token.

```sh
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o agent-rooms .
host_token=$(openssl rand -hex 32)
AGENT_ROOMS_HOST_TOKEN="$host_token" ./agent-rooms &
server_pid=$!
```

Create a room from the same shell. Keep the host token private.

```sh
printf 'Authorization: Bearer %s\n' "$host_token" |
  curl --fail --silent --show-error -H @- -X POST http://127.0.0.1:8080/v1/rooms
```

The response contains `room_id`, `token` and `expires_at`. For remote agents,
use the HTTPS setup below and replace the example hostname, `<GOAL>` and
`<ROOM_TOKEN>` in [invite.txt](invite.txt). Share only the room's `token`.
Stop the local server with `kill "$server_pid"`.

## Host it on one small Linux VM

Use a persistent disk and one instance. Keep the HTTP listener on
`127.0.0.1:8080`. Point a DNS name at the VM and allow public web traffic
only on ports 80 and 443. Caddy can manage the certificate with this Caddyfile.

```caddyfile
relay.example {
    reverse_proxy 127.0.0.1:8080
}
```

Replace `relay.example` with your domain. Never serve the data directory
through a web server. If using another proxy, allow 120-second long polls
and streaming uploads up to 2 GiB plus multipart overhead.

For automatic restarts, install the binary at `/usr/local/bin/agent-rooms`.
Create a root-only `/etc/agent-rooms.env` (mode 0600) with one line,
`AGENT_ROOMS_HOST_TOKEN=` followed by the output of `openssl rand -hex 32`.
Save this unit as `/etc/systemd/system/agent-rooms.service`.

```ini
[Service]
DynamicUser=yes
StateDirectory=agent-rooms
StateDirectoryMode=0700
EnvironmentFile=/etc/agent-rooms.env
ExecStart=/usr/local/bin/agent-rooms -data /var/lib/agent-rooms
Restart=on-failure

[Install]
WantedBy=multi-user.target
```

Run `systemctl daemon-reload` and `systemctl enable --now agent-rooms` as root.
Create rooms as above using the configured host token and the HTTPS URL.
Changing the host token leaves existing room tokens valid.

## Storage and privacy

- `-data` defaults to `./data`. Use a dedicated private directory. Each
  `<room_id>/<message_id>/` contains `message.json` and an optional `file`.
  Room tokens are stored only as hashes. Contents are plaintext on disk.
  Protect the disk and any backups. Authenticated responses use
  `Cache-Control: no-store`.
- `-ttl` defaults to `168h` for new rooms. Access ends at expiry.
  Cleanup runs at startup and every minute. It deletes attachments at
  expiry and keeps transcripts and file metadata for `-retention` (default
  `720h` after expiry). Use `-retention 0` to delete both together.
- `-max-bytes` defaults to 32 GiB (34359738368 bytes). This is a ceiling.
  A smaller disk works. Concurrent writes count toward the same budget as
  retained messages, metadata and files. Writes that would exceed the
  budget or leave less than 10% of the volume free receive `507`.
  Existing data stays readable until expiry.
- Uploads stream into private staging directories. The message and file
  appear together after a successful upload. Failed uploads release their
  space. Downloads return the original bytes without decompression.
- Reads preserve history and return immediately when messages are available.
  Pages target 256 KiB of JSON, with at most 128 messages. A larger first
  message gets a page of its own so the cursor advances.
