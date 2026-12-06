# Jetson Qwen API gateway

The public Linux server runs Caddy and the Go gateway in Docker. A host OpenSSH service forwards a private loopback port to the model HTTP server on the Jetson. Clients use an OpenAI-compatible base URL and their own Bearer key.

```text
Client → HTTPS / Caddy → Go gateway :18081 → SSH tunnel :18080 → Jetson model API
```

The example requires Linux Docker Engine with host networking, Docker Compose v2, OpenSSH, and systemd for automatic tunnel startup. The model runner must implement `GET /v1/models` and `POST /v1/chat/completions`. The gateway passes supported chat options through to the runner.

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

## 2. Configure HTTPS and issue a key

Point your API hostname's DNS at the public server. Allow inbound TCP ports 80 and 443 for Caddy and certificate issuance. If you already have a reverse proxy on those ports, use it for HTTPS and start only the `gateway` Compose service. Its local address is `127.0.0.1:18081`. The tunnel port is also loopback-only.

Run these commands from this project directory on that server as your Docker-enabled account.

```bash
umask 077
mkdir -p config
touch config/keys.txt
printf 'API_DOMAIN=api.example.com\nGATEWAY_UID=%s\nGATEWAY_GID=%s\n' \
  "$(id -u)" "$(id -g)" > .env
```

Edit `.env` and replace `api.example.com` with your hostname. The UID/GID settings let standard Linux Docker Engine read your private configuration. With user namespace remapping or rootless Docker, ensure the mapped container user can read the mounted directory and that the container can reach host loopback. Standard Linux Docker Engine is the deployment target.

```bash
docker compose build gateway
docker compose run --rm --no-deps gateway generate-key
```

Copy the printed digest into `config/keys.txt` as one entry per line in the form `alice PRINTED_SHA256_DIGEST`. Give the matching plaintext key only to Alice via a private channel. Repeat for each person. To revoke a key, remove its line. Reload changed keys with `docker compose restart gateway`. The gateway starts with zero authorized callers if the file is empty.

```bash
docker compose up -d
docker compose logs -f gateway caddy
```

`MAX_CONCURRENT` in `.env` controls simultaneous requests across all keys and defaults to 1. Busy requests receive HTTP 429. After changing environment variables, run `docker compose up -d` to recreate affected services.

## 3. Call the API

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

For OpenAI-compatible SDKs, use `https://api.example.com/v1` as the base URL. Omit `stream` for a single JSON response. A missing or revoked key produces HTTP 401, a busy gateway produces 429, and an unavailable upstream produces 502. `GET /healthz` checks the gateway process. Use an authenticated call to `/v1/models` to test the full inference path.
