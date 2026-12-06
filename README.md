# Jetson Qwen API service

Run a managed OpenAI-compatible inference service for your Jetson behind your own HTTPS domain.

```text
Browser or API client → Caddy → Go service → SSH tunnel → Jetson model API
                                  │
                                  ├── SQLite accounts, sessions, keys, usage and audit
                                  └── Bounded response cache and inference concurrency
```

- **Administrators** create users, generate one-time setup links, issue and revoke API keys, set request limits, disable accounts and review activity.
- **Users** set their own passwords using setup links and view their key prefixes, request limits and usage. Administrators share each full API key through a private channel. The service shows the key only on issuance and stores its SHA-256 digest.
- The API supports `GET /v1/models` and `POST /v1/chat/completions`, including streaming. The Jetson runner must expose these OpenAI-compatible endpoints.

The deployment targets a single Linux server running Docker Engine with host networking, Docker Compose v2, OpenSSH and systemd. The Go and tunnel ports stay on loopback. Caddy manages HTTPS on ports 80 and 443.

## 1. Connect the public server to the Jetson

On the public server, as the same Linux account that already connects to the Jetson, configure an SSH alias in `~/.ssh/config` if you do not already have one.

```sshconfig
Host jetson-model
    HostName JETSON_SSH_HOST
    User JETSON_SSH_USER
    ProxyJump BASTION_ALIAS
    IdentityFile ~/.ssh/YOUR_EXISTING_KEY
    IdentitiesOnly yes
```

Omit `ProxyJump` if the server itself is already the jump host and it connects directly to the Jetson. Use your existing SSH options for both hops. Verify both host keys via a trusted source and confirm that the service account can authenticate noninteractively before enabling systemd. The SSH daemon on the Jetson must permit local TCP forwarding.

Start a foreground tunnel from the server with the following command. Replace the final `8000` with the runner's HTTP port on the Jetson. Typical examples are 11434 for Ollama, 8080 for llama.cpp, and 8000 for vLLM. If the runner listens on a specific Jetson IP only, replace the second `127.0.0.1` with that IP.

```bash
ssh -NT -o BatchMode=yes -o StrictHostKeyChecking=yes \
  -o ExitOnForwardFailure=yes \
  -L 127.0.0.1:18080:127.0.0.1:8000 jetson-model
```

From another server shell, confirm that the tunnel reaches the OpenAI API and note the exact model ID in the response.

```bash
curl -fsS http://127.0.0.1:18080/v1/models
```

If the runner requires its own Bearer key, include it in that test. For the gateway, save that token in `config/upstream-key` with mode 600 and set `UPSTREAM_KEY_FILE=/config/upstream-key` in `.env`. Keep the runner key private.

Stop the foreground tunnel. In `jetson-tunnel.service`, update the Linux service account, SSH alias, and forwarding destination to match the successful command. Install the service.

```bash
sudo install -m 0644 jetson-tunnel.service /etc/systemd/system/jetson-tunnel.service
sudo systemctl daemon-reload
sudo systemctl enable --now jetson-tunnel.service
sudo journalctl -u jetson-tunnel.service -n 25
```

## 2. Configure HTTPS and bootstrap the service

Point your API hostname's DNS at the server and allow inbound TCP ports 80 and 443. If an existing proxy owns those ports, configure it to preserve the external Host header and proxy to `127.0.0.1:18081`. Then run only the `gateway` Compose service.

Run these commands from the project directory under your Docker-enabled deployment account. On an existing installation, keep your current `.env` and add or update the values shown below.

```bash
umask 077
mkdir -p config data
chmod 700 config data

# First deployment only. Substitute your actual domain.
printf 'API_DOMAIN=api.example.com
GATEWAY_UID=%s
GATEWAY_GID=%s
' \
  "$(id -u)" "$(id -g)" > .env

# Enter a strong administrator password of 12–72 bytes.
read -rsp 'Initial admin password: ' admin_password
printf '
'
printf '%s
' "$admin_password" > config/admin-password
unset admin_password

docker compose up -d --build
docker compose logs gateway
```

The initial username is `admin`. Set `ADMIN_USERNAME` in `.env` before first startup to use another username. Once the login works, remove the bootstrap password file. Subsequent startups load the administrator account from SQLite. The credentials in `config/` and the database in `data/` are ignored by Git.

Open `https://api.example.com/admin` and sign in. Use **Create a user** to generate a single-use, 48-hour password setup link. Then select that account in **Issue an API key**. Give the user the setup link and their API key privately. The user dashboard is available at the same domain after sign-in.

Revoking a key immediately blocks future requests made with it. Disabling an account blocks its keys and invalidates its browser sessions. Resetting a setup link invalidates existing browser sessions and leaves API keys under the administrator's separate control. Requests already in flight can finish.

## 3. Upgrade from the file-based gateway

Keep the existing tunnel and upstream configuration. Create the data directory and bootstrap the administrator as above. Provision the corresponding accounts in the admin panel and import any existing key digest into its owner's account. Back up the existing file before retiring it.

```bash
docker compose exec gateway /gateway import-key alice legacy-sdk PRINTED_SHA256_DIGEST
```

Existing clients can continue to use their original plaintext keys after their digest is imported. A previously imported digest cannot be imported again, including after revocation.

## 4. Call the API

Set `JETSON_API_KEY` in the client environment using the issued key. Replace the host and model ID with your values.

```bash
curl -fsS https://api.example.com/v1/models \
  -H "Authorization: Bearer ${JETSON_API_KEY}"

curl -fsSN https://api.example.com/v1/chat/completions \
  -H "Authorization: Bearer ${JETSON_API_KEY}" \
  -H 'Content-Type: application/json' \
  -d '{
    "model": "MODEL_ID_FROM_V1_MODELS",
    "messages": [{"role":"user","content":"Hello"}],
    "max_tokens": 128,
    "stream": true
  }'
```

Use `https://api.example.com/v1` as the base URL in an OpenAI-compatible SDK.

## Caching and load protection

- Model lists are cached per account for 30 seconds. Non-streaming chat can opt into a five-minute exact-request cache by sending `X-Cache-Mode: allow`. The match includes the raw JSON body, account and relevant content headers. Use this flag when reusing the previous completion is acceptable.
- Simultaneous identical cacheable calls for the same account wait on one upstream request when that request returns cacheable JSON. Streaming, errors, and responses over 1 MiB bypass cache storage. Responses expose `X-Cache: HIT`, `MISS`, or `BYPASS`.
- The cache stays in memory and evicts least-recently-used entries at 512 entries or 32 MiB of response bodies. It starts empty after a restart. Separate accounts have separate entries.
- All admitted API requests, including cache hits, count toward the owner's per-minute limit. `MAX_CONCURRENT` in `.env` caps simultaneous upstream calls across all accounts and defaults to 1. The service returns HTTP 429 with `Retry-After` when either limit is reached.
- The dashboard reports admitted requests, cache hits and failed admitted requests. Audit events record account and key management changes. Prompts and plaintext keys are excluded from SQLite and service logs.

## Operations

- `GET /healthz` checks the HTTP process and SQLite. An authenticated `GET /v1/models` can return a cached result for up to 30 seconds. Check the Jetson directly through the tunnel for live upstream health.
- Keep one active gateway instance per SQLite database. Use the SQLite backup API or stop the gateway before copying `data/` to make a consistent backup. Treat backups as private account data.
- Browser sessions require HTTPS. The default configuration uses Caddy to terminate TLS. Host networking and volume mappings assume standard Linux Docker Engine. With user namespace remapping or rootless Docker, verify host loopback access and mapped data directory permissions.
- Run `go test ./...` with Go 1.26 or later to verify the service with a mock model upstream.
