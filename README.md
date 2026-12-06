# Jetson Qwen API service

Run a managed OpenAI-compatible inference service for your Jetson behind your own HTTPS domain.

```text
Browser or API client → Caddy → Go service → HTTP(S) → Jetson model API
                                  │
                                  ├── SQLite accounts, sessions, keys, usage and audit
                                  └── Bounded response cache and inference concurrency
```

- **Administrators** create users, generate one-time setup links, issue and revoke API keys, set request limits, disable accounts and review activity.
- **Users** set their own passwords using setup links and view their key prefixes, request limits and usage. Administrators share each full API key through a private channel. The service shows the key only on issuance and stores its SHA-256 digest.
- The API supports `GET /v1/models` and `POST /v1/chat/completions`, including streaming. The Jetson runner must expose these OpenAI-compatible endpoints.

The deployment targets a single Linux server running Docker Engine with host networking and Docker Compose v2. The Go service listens on loopback for Caddy and connects directly to the Jetson API. Caddy manages HTTPS on ports 80 and 443.

## 1. Verify the Jetson HTTP API

Use the Jetson address and model runner port that are reachable from the Docker server. Bind the model runner to its private network interface and allow the server to reach its API port. Typical ports are 11434 for Ollama, 8080 for llama.cpp, and 8000 for vLLM.

From the Docker server, test the API and note the exact model ID returned:

```bash
curl -fsS http://192.168.1.50:11434/v1/models
```

Set `UPSTREAM_URL` to that server-reachable origin without the `/v1` path. HTTP works on a trusted private network. Use HTTPS with a trusted certificate if the connection crosses an untrusted network.

If the model runner requires a Bearer token, include it in the test. Save it with mode 600 as `config/upstream-key` and set `UPSTREAM_KEY_FILE=/config/upstream-key` in `.env`. The gateway sends this token upstream and validates each client's gateway key locally.

## 2. Configure HTTPS and bootstrap the service

Point your API hostname's DNS at the server and allow inbound TCP ports 80 and 443. If an existing proxy owns those ports, configure it to preserve the external Host header and proxy to `127.0.0.1:18081`. Then run only the `gateway` Compose service.

Run these commands from the project directory under your Docker-enabled deployment account. On an existing installation, keep your current `.env` and add or update the values shown below.

```bash
umask 077
mkdir -p config data
chmod 700 config data

# First deployment only. Substitute your domain and the Jetson's reachable origin.
printf 'API_DOMAIN=api.example.com\nUPSTREAM_URL=http://192.168.1.50:11434\nGATEWAY_UID=%s\nGATEWAY_GID=%s\n' \
  "$(id -u)" "$(id -g)" > .env

# Enter a strong administrator password of 12–72 bytes.
read -rsp 'Initial admin password: ' admin_password
printf '\n'
printf '%s\n' "$admin_password" > config/admin-password
unset admin_password

docker compose up -d --build
docker compose logs gateway
```

The initial username is `admin`. Set `ADMIN_USERNAME` in `.env` before first startup to use another username. Once the login works, remove the bootstrap password file. Subsequent startups load the administrator account from SQLite. The credentials in `config/` and the database in `data/` are ignored by Git.

Open `https://api.example.com/admin` and sign in. Use **Create a user** to generate a single-use, 48-hour password setup link. Then select that account in **Issue an API key**. Give the user the setup link and their API key privately. The user dashboard is available at the same domain after sign-in.

Revoking a key immediately blocks future requests made with it. Disabling an account blocks its keys and invalidates its browser sessions. Resetting a setup link invalidates existing browser sessions and leaves API keys under the administrator's separate control. Requests already in flight can finish.

## 3. Upgrade from the file-based gateway

Set `UPSTREAM_URL` in your existing `.env` to the direct Jetson API origin. Create the data directory and bootstrap the administrator as above. Provision the corresponding accounts in the admin panel and import any existing key digest into its owner's account. Back up the existing file before retiring it.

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

- `GET /healthz` checks the HTTP process and SQLite. An authenticated `GET /v1/models` can return a cached result for up to 30 seconds. Call `$UPSTREAM_URL/v1/models` directly from the server to check upstream health.
- Keep one active gateway instance per SQLite database. Use the SQLite backup API or stop the gateway before copying `data/` to make a consistent backup. Treat backups as private account data.
- Browser sessions require HTTPS. The default configuration uses Caddy to terminate TLS. Host networking and volume mappings assume standard Linux Docker Engine. With user namespace remapping or rootless Docker, verify host loopback access and mapped data directory permissions.
- Run `go test ./...` with Go 1.26 or later to verify the service with a mock model upstream.

## GitHub Actions CI/CD

Pull requests to `main` run Go checks, validate Compose and build the Docker image. Pushes to `main` or `v*` tags publish to `ghcr.io/<owner>/jetson-qwen-api`. Each image gets a commit tag. `main` also gets `latest` and a release gets its Git tag. The deploy job uses the published image digest.

For a registry-based server install, copy `deploy/compose.yml` to `/opt/jetson-qwen-api/compose.yml` and copy `Caddyfile` beside it. In that server directory, create `config/`, `data/`, and `.env` using the setup above. Set these values in `.env`, substituting your actual Jetson origin:

```dotenv
GATEWAY_IMAGE=ghcr.io/mehrfarhadi/jetson-qwen-api:latest
UPSTREAM_URL=http://192.168.1.50:11434
```

Once the image has been published and the deploy user can pull it, start both services with `docker compose -f compose.yml up -d`. If an existing proxy serves HTTPS, start just `gateway`. The server Compose file keeps SQLite in `./data` and Caddy's certificate data in a named volume.

To enable automatic deployment, point the workflow at that server directory. It will update the gateway using the image digest produced by the build.

Configure a GitHub `production` environment and set these Actions values:

| Scope | Name | Value |
| --- | --- | --- |
| Repository variable | `DEPLOY_ENABLED` | `true` to enable deployment |
| Repository or environment variable | `DEPLOY_PATH` | Directory containing the Compose files. Defaults to `/opt/jetson-qwen-api` |
| Environment secret | `HOST` | Gateway server hostname or IPv4 address |
| Environment secret | `USER` | SSH user with Docker access |
| Environment secret | `KEY` | SSH private key for the deployment account |
| Environment secret | `PORT` | SSH port. Defaults to `22` |
| Environment secret | `SSH_FINGERPRINT` | Verified SHA256 fingerprint of the gateway server's SSH host key |

On the gateway server, run `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub -E sha256` for its Ed25519 host key and copy the `SHA256:…` value into `SSH_FINGERPRINT`.

For a private GHCR image, sign in on the server as the same Linux account configured in the Actions `USER` secret. Use a GitHub personal access token (classic) with `read:packages` from an account that can read the package. Run these commands in Bash:

```bash
read -rsp 'GHCR read token: ' ghcr_token
printf '\n'
printf '%s\n' "$ghcr_token" | docker login ghcr.io -u YOUR_GITHUB_USERNAME --password-stdin
unset ghcr_token
docker pull ghcr.io/mehrfarhadi/jetson-qwen-api:latest
```

In CI, the GitHub runner pulls the digest from GHCR and transfers the image over host-verified SSH. The server loads it locally and Compose starts it with registry pulls disabled. The server only needs GHCR credentials for manual pulls. The deployment user needs Docker Compose v2. The job recreates the gateway and checks `/healthz`, which verifies the Go service and SQLite. This SSH connection is for deploying to the gateway server. Inference traffic goes directly to the Jetson over HTTP(S).
