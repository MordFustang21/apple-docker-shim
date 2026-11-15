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
expands aliases.

| Command | Options |
| --- | --- |
| `version`, `pull IMAGE`, `inspect CONTAINER` | No options |
| `run -d IMAGE [COMMAND [ARG...]]` | `-d`, `--detach`, `--rm`, `--name`, `--entrypoint`, `--network`, `--user`, `--workdir`, `-e`/`--env`, `-v`/`--volume`, `-p`/`--publish` |
| `ps` | `-a`/`--all` |
| `logs CONTAINER` | `-f`/`--follow`, `--tail` |
| `stop CONTAINER` | `-t`/`--time` in seconds |
| `rm CONTAINER` | `-f`/`--force` |

Put options before the image or container name. A publish value of
`80`, `0:80`, or `127.0.0.1:0:80` requests a dynamic TCP host port.
Use `inspect` to find that port.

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

- Apple combines stdout and stderr in its container log output. The shim
  sends the combined output in Docker log frames for containers without a TTY.
- Dynamic ports support TCP. They require the shim daemon to forward traffic
  while the container runs.
- Use directory bind mounts. For file copy into a running container, use the
  archive API with an image that has `tar`.
- Interactive run, CLI exec, image builds, and Compose are outside the
  supported CLI commands.
