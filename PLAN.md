# Project Plan: `apple-docker-shim` (Docker Engine API Shim for `apple/container`)

## 1. Objective
Build a lightweight Go daemon that exposes a Docker-compatible Unix domain socket (`unix://$HOME/.apple-docker.sock`) and translates Docker Engine REST API calls into native `apple/container` CLI commands. 

Ship one Go binary with two entry points: `apple-docker-shim serve` starts the daemon, and `apple-docker-shim <command>` runs the built-in CLI. Users need Apple’s `container` runtime. The shim does not need Docker CLI or Docker Desktop.

The goal is to let tools, scripts, and applications that use Docker commands or the Docker Engine API run against Apple's container runtime on Apple Silicon. This includes local development, automation, and integration tests. Testcontainers is one compatibility target. The first release covers the commands and API routes listed below.

---

## 2. Architecture & Design Principles
* **Transport:** HTTP/1.1 over a Unix domain socket (`net.Listen("unix", sockPath)`).
* **API Version Target:** Docker Engine API `v1.43`–`v1.44` (standard baseline for modern `dockerode` and `testcontainers-node`). Note: Clients often prefix routes with `/v1.xx/` (e.g., `/v1.44/containers/create`). The router must strip optional `/v{major}.{minor}` prefixes before matching routes.
* **Execution Backend:** Shell out directly to the `container` binary via `os/exec`, parsing JSON output (`--format json` or `container inspect`) where needed.
* **State Tracking:** Use Apple’s runtime as the source of truth for container and network lifecycle state. Track Docker-specific metadata that the backend cannot report, including anonymous volume ownership. Preserve ownership across daemon restarts before enabling automatic cleanup.
* **Fail-Loud Discovery:** Implement a catch-all HTTP middleware/handler that logs any unimplemented `METHOD /path` with a `501 Not Implemented` status so missing endpoints during test runs are immediately obvious.

---

## 3. Recommended Tech Stack & Dependencies
* **Language:** Go 1.22+ (utilize standard libraries `slog` `net/http` `ServeMux` with method and wildcard routing like `POST /containers/{id}/start`).
* **Types:** Pin the Docker Engine API types for the selected API version. Verify request and response shapes with real clients.
* **CLI Framework (Optional):** Standard `flag` package for daemon flags (`--socket`, `--debug`, `--cleanup-on-exit`).

---

## 4. Phased Implementation Plan

### Phase 1: Skeleton, Socket Server & Handshake Endpoints
Set up the HTTP-over-Unix-socket listener, version prefix stripping middleware, request logger, and basic daemon handshake endpoints.

* **Tasks:**
  1. Check for a live listener before removing a stale socket file; bind `net.Listen("unix", sockPath)` with `0600` permissions; handle `SIGINT`/`SIGTERM` for graceful socket cleanup.
  2. Write middleware to validate the requested API version before stripping the prefix from `r.URL.Path`.
  3. Implement health/handshake routes:
     * `GET /_ping` -> Return `200 OK` with body `OK` and header `Api-Version: 1.44`.
     * `HEAD /_ping` -> Return `200 OK` with headers only.
     * `GET /version` -> Return JSON matching `types.Version` (`Version: "<shim release version>"`, `MinAPIVersion: "1.43"`, `ApiVersion: "1.44"`, `Os: "linux"`, `Arch: "arm64"`).
     * `GET /info` -> Return minimal valid `types.Info` JSON (`OSType: "linux"`, `Architecture: "aarch64"`, `OperatingSystem: "macOS (apple/container)"`).
  4. Implement catch-all handler logging unhandled routes without logging request bodies.

### Phase 2: Image Management
`testcontainers-node` checks for local images before pulling.

* **Tasks:**
  1. `GET /images/json` -> Run `container image list --format json`, map fields (`Id`, `RepoTags`, `Size`, `Created`) to `[]image.Summary`. Support `filters` query param (specifically `reference` filtering).
  2. `GET /images/{name}/json` -> Run `container image inspect <name>`, return `types.ImageInspect` (or `404 Not Found` if missing so `dockerode` triggers a pull).
  3. `POST /images/create` -> Parse `fromImage` and `tag` query params. Run `container image pull <image>:<tag>`. Stream progress lines (`{"status":"Pulling..."}`) as chunked JSON (`application/json`) until exit `0`, as `dockerode` waits for the HTTP stream to close before proceeding.

### Phase 3: Container Lifecycle (`Create` -> `Start` -> `Inspect` -> `Stop` -> `Remove`)
Map Docker’s create and start calls to Apple’s native `container create` and `container start` commands.

* **Tasks:**
  1. **Two-Step Execution Strategy:**
     * On `POST /containers/create`: Parse `container.Config` and `container.HostConfig`. Run `container create` with the translated options. After it succeeds, return `201 Created` with `{"Id": "<id>", "Warnings": []}`.
     * On `POST /containers/{id}/start`: Resolve the existing backend container and run `container start`. Verify inspect and remove work before start and after a daemon restart.
  2. **Flag Translation Mapping:**
     * `Image` & `Cmd` & `Entrypoint` -> positional args / `--entrypoint`
     * `Env` (`["KEY=VAL"]`) -> `-e KEY=VAL`
     * `HostConfig.PortBindings` -> `-p <HostPort>:<ContainerPort>` (if `HostPort` is `""` or `"0"`, verify that the runtime can assign and report a dynamic host port).
     * `HostConfig.Binds` -> `-v <host>:<container>[:ro]`
     * `HostConfig.AutoRemove` -> `--rm`
     * `HostConfig.NetworkMode` -> `--network <net>` (ignore `"default"` / `"bridge"`).
  3. `GET /containers/{id}/json` -> Run `container inspect <id>`, parse JSON output, and map to `types.ContainerJSON`:
     * Populate `State` (`Running`, `Status`, `ExitCode`).
     * Populate `NetworkSettings.Ports` (`nat.PortMap`) with the actual bound host IP (`127.0.0.1`) and host port. **Critical:** `testcontainers-node` reads this exact structure to know which port to connect to.
  4. `POST /containers/{id}/stop` -> Run `container stop <id>`, return `204 No Content`.
  5. `DELETE /containers/{id}` -> Run `container rm -f <id>` (if `force=true`), clean up any tracked anonymous volumes, return `204 No Content`.
  6. `GET /containers/{id}/logs` -> Run `container logs <id>` (support `stdout`, `stderr`, `follow` params). Note: Docker multiplexes stdout/stderr with an 8-byte header (`[STREAM_TYPE, 0, 0, 0, SIZE1, SIZE2, SIZE3, SIZE4]`) when `Tty: false`. Implement Docker's multiplexed stream framing so `dockerode` log parsers don't corrupt output.

### Phase 4: Networking & Volumes
Required for multi-container tests and database initialization mounts.

* **Tasks:**
  1. `POST /networks/create` -> Run `container network create <name>`, return `201 Created` with `{"Id": "<name>"}`.
  2. `GET /networks` & `GET /networks/{id}` -> Run `container network list --format json` / inspect.
  3. `DELETE /networks/{id}` -> Run `container network rm <id>`, return `204 No Content`.
  4. `POST /volumes/create` & `DELETE /volumes/{id}` -> Map to `container volume create` and `container volume rm`.

### Phase 5: Exec & Archive Copy
Used when tests run setup commands or copy config files into running containers.

* **Tasks:**
  1. `POST /containers/{id}/exec` & `POST /exec/{id}/start` -> Store exec command config on create; execute via `container exec <id> <cmd>` on start, returning multiplexed stdout/stderr stream.
  2. `PUT /containers/{id}/archive` -> Accept tar stream from `dockerode` (`copyFileToContainer`), extract to a temporary host folder, and copy into container or mount.

### Built-in CLI (First Release)

* Implement `version`, `pull`, detached `run`, `ps`, `inspect`, `logs`, `stop`, and `rm`. Document the supported flags and reject unsupported flags with a clear error.
* Use the Docker-compatible API over the Unix socket for all runtime operations. The CLI defaults to the daemon’s socket and accepts a Unix socket override through `DOCKER_HOST`. Testcontainers connects directly to the same socket.
* For detached `run`, create the container, pull and retry if the image is missing, then start it and print its ID. Include `GET /containers/json` for `ps` and test the `--rm` lifecycle.
* Document `alias docker='apple-docker-shim'` as an optional shell shortcut. For scripts, use the binary name directly. Shell aliases do not apply to tools that spawn a `docker` executable.
* Defer interactive `run`, CLI `exec`, image builds, and Compose. Interactive support requires attach, terminal I/O, resize, and wait behavior.

---

## 5. Known Edge Cases & Mitigations

| Edge Case | Cause in `apple/container` | Shim Mitigation Strategy |
| :--- | :--- | :--- |
| **Testcontainers Ryuk Sidecar** | Ryuk tries to bind-mount `/var/run/docker.sock` into a Linux micro-VM, which fails across macOS/VM boundaries. | Document setting `TESTCONTAINERS_RYUK_DISABLED=true` in test environments. Implement a `--cleanup` sweep in the Go daemon on exit/startup to reap only shim-owned resources from test runs known to have ended. |
| **Single-File Bind Mounts** | `apple/container` uses VirtioFS directory sharing and can reject single-file mounts (e.g., `-v /tmp/my.cnf:/etc/my.cnf`). | Detect in `POST /containers/create` if a host bind path is a file (`os.Stat(p).IsDir() == false`). Stage the file into a temporary directory managed by the shim or copy it in post-start. |
| **Ephemeral Port Discovery** | `testcontainers` binds container ports to host port `0` and inspects the container to find the assigned port. | Verify that the runtime can allocate a dynamic host port and that inspect reports it. If it cannot, validate a listener that holds the port while forwarding traffic before claiming dynamic port support. |
| **DNS Resolution** | `apple/container` may append local domain suffixes (e.g., `.test`) rather than bare container names. | Configure `container system dns` defaults or attach `--name` aliases consistently when containers join user-created networks. |
| **Anonymous Volume Leaks** | `container rm` does not automatically delete anonymous volumes created via `-v /container/path`. | Track volume IDs associated with each container ID in memory and invoke `container volume rm` during `DELETE /containers/{id}`. |

---

## 6. Verification & Testing Strategy
1. **Unit Tests:** Test JSON translation between `dockerode` payloads and `container` CLI argument slices without requiring VM execution.
2. **Built-in CLI smoke test on Apple Silicon:** Use a Mac with Apple’s runtime and no Docker CLI. Start the daemon in one terminal. In another, test both the binary and the alias.

   ```zsh
   apple-docker-shim version
   alias docker='apple-docker-shim'
   docker pull nginx:alpine
   id=$(docker run -d -p 127.0.0.1:8080:80 nginx:alpine)
   docker ps
   docker inspect "$id"
   curl --fail http://127.0.0.1:8080/
   docker logs "$id"
   docker stop "$id"
   docker rm "$id"
   ```

3. **Node.js integration test:** Pin Testcontainers and run with `DOCKER_HOST="unix://$HOME/.apple-docker.sock"`. Verify image pull, dynamic port discovery, readiness, and cleanup. Run two copies in parallel to check port allocation and cleanup isolation. If Ryuk is disabled, set `TESTCONTAINERS_RYUK_DISABLED=true` and verify the documented cleanup path.
4. **Optional Docker CLI compatibility test:** Point a separately installed stock Docker CLI at the socket with `DOCKER_HOST` and repeat the supported workflows. Docker is only needed for this optional check.
