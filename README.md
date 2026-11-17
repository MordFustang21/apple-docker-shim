# Apple Docker Shim

Apple Docker Shim lets tools, scripts, and applications use Docker commands
and the Docker Engine API with Apple's `container` runtime on Apple Silicon.
It serves a subset of API versions 1.43 and 1.44 over a local Unix socket.
The built-in CLI uses the same socket as API clients.

## Start the daemon

```sh
container system start
go build -o apple-docker-shim .
./apple-docker-shim serve
```

The default socket is `$HOME/.apple-docker.sock`. Use `serve --socket PATH`
to select a different socket. Use `serve --debug` to enable debug logging.

## Use the built-in CLI

Add the binary to your `PATH` to use the commands below. Set
`DOCKER_HOST=unix:///absolute/path` to select a different Unix socket.

```sh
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

Use the binary name in scripts. A shell alias applies only in a shell that
expands aliases. If a tool calls the `docker` executable directly, put a
link to the shim named `docker` in a directory at the front of that tool's
`PATH`. For example, after building the shim in the current directory:

```sh
shim_bin=$(mktemp -d)
ln -s "$PWD/apple-docker-shim" "$shim_bin/docker"
PATH="$shim_bin:$PATH" go test ./...
```

| Command | Options |
| --- | --- |
| `version`, `pull IMAGE` | No options |
| `run IMAGE [COMMAND [ARG...]]` | `-d`, `--detach`, `--rm`, `--name`, `--entrypoint`, `--network`, `--user`, `--workdir`, `-e`/`--env`, `-v`/`--volume`, `-p`/`--publish`, `-P`/`--publish-all`, `--tmpfs` |
| `inspect CONTAINER` | `-f`/`--format` (Go template) |
| `exec CONTAINER COMMAND [ARG...]` | `-e`/`--env`, `-u`/`--user`, `-w`/`--workdir` |
| `ps` | `-a`/`--all` |
| `logs CONTAINER` | `-f`/`--follow`, `--tail` |
| `stop CONTAINER` | `-t`/`--time` in seconds |
| `rm CONTAINER` | `-f`/`--force` |

Put options before the image or container name. Plain `run` shows live
container output and returns the container exit code. Use `run -d` to start
in the background and print the container ID. A publish value of
`80`, `0:80`, or `127.0.0.1:0:80` requests a dynamic TCP host port.
Use `inspect` to find that port. `-P` requests dynamic host ports for the
image's exposed ports. Dynamic port publishing supports TCP. If Apple
starts with a custom `--app-root`, set `APPLE_CONTAINER_APP_ROOT` to that
path when you start the shim so it can read the image config.
`--tmpfs /path` mounts a temporary filesystem inside the container.

## Connect Docker API clients

Set `DOCKER_HOST` for clients that read it. For other clients, set the Unix
socket path in the client configuration.

```sh
export DOCKER_HOST="unix://$HOME/.apple-docker.sock"
```

### Testcontainers

```sh
export DOCKER_HOST="unix://$HOME/.apple-docker.sock"
export TESTCONTAINERS_RYUK_DISABLED=true
```

Call the test library's stop and remove methods during teardown. If the
test process exits before teardown, use `ps -a` to identify its resources
and `rm -f CONTAINER` to remove them. Use `serve --cleanup` to remove
shim-owned anonymous volumes with missing containers at startup and shutdown.

## Runtime limits

- For containers the shim starts without a TTY, it saves stdout and stderr
  separately in the `.logs` directory next to the socket. The logs API can
  select either stream. When a client selects both streams, the shim does
  not guarantee their relative order. The tail limit applies to each stream.
- For containers without a shim capture, Apple supplies combined logs.
  The shim uses stdout for that combined output. TTY output is a single stream.
- Dynamic ports support TCP. They require the shim daemon to forward traffic
  while the container runs.
- Use directory bind mounts. For file copy into a running container, use the
  archive API with an image that has `tar`.
- Interactive stdin and TTY, image builds, and Compose are outside the
  supported CLI commands.
