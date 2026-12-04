# GoPM

[简体中文](README_ZH.md)

GoPM supervises long-running processes on Linux, macOS and Windows. Use its web console to manage applications and inspect logs, or use the CLI and versioned HTTP API to automate operations.

- Start, stop and restart applications. Inspect historical and live logs, host processes and listening ports.
- Save configuration drafts, apply changes and roll back to earlier versions. Preview configuration imports and export redacted YAML.
- Register job presets with fixed executables and typed parameters. Use scoped API keys to control which applications and operations an automation can access.
- Run GoPM under a service manager. Its guardian supervises the worker and cleans up managed processes during shutdown or restart.

## Install

Download and unpack the archive for your operating system and architecture from [GitHub Releases](https://github.com/navyran/gopm/releases). Put `gopm` or `gopm.exe` on your `PATH`.

To build from a checkout, use Go 1.27.4 as declared in [go.mod](go.mod). The web assets are embedded in the binary.

```sh
go build -o gopm .
```

On Windows, use `go build -o gopm.exe .`.

## Quick start

1. Run `gopm start-server -f` to start GoPM in the foreground.
2. On the GoPM host, open the [login page](http://127.0.0.1:11313/login). On a fresh instance, sign in as `admin` with the initial password shown there, then change it under **Security**.
3. In the [management console](http://127.0.0.1:11313/manage), open **Applications → Register application**. Enter an application ID, a start command and its working directory. Choose a command that stays in the foreground.
4. Start the application and open its logs in the console to verify that it is running.

For a local test with Python 3 installed, register an app named `demo` with `python3 -m http.server --bind 127.0.0.1 8000` as its start command. On Windows with the Python launcher, use `py -3 -m http.server --bind 127.0.0.1 8000`. Set the working directory to a folder containing only test files.

For CLI access, create an API key in the console and provide it through the `GOPM_API_KEY` environment variable. Give the key `apps:read` to list its assigned apps and `apps:operate` to start and stop them.

```sh
gopm status
gopm start demo
gopm stop demo
```

## Configuration

The default GoPM home is `.gopm` in the operating-system account's home directory. Set `GOPM_HOME_DIR` to use a different GoPM home.

| Path relative to the GoPM home | Contents |
| --- | --- |
| `conf/config.yml` | Instance settings, including the listen address and CLI server URL |
| `conf/programs.yml` | Applied application definitions |
| `conf/security.json` | Administrator and API key state |
| `log/` | Application logs |

`gopm --conf /absolute/path/config.yml start-server -f` selects a different instance configuration. GoPM reads `programs.yml` next to that file and keeps application logs under the GoPM home. Use the same `--conf` path for CLI commands targeting that instance.

New instances listen on `127.0.0.1:11313`. When choosing a different address or port, set both `server.addr` and the URL used by the CLI, `client.server_url`. For service setup, remote access and account recovery, see the [deployment guide](deploy/README.md).

On Windows, leave an application's `user` empty to inherit the GoPM process account. An explicit `user` must resolve to that same Windows account. Give it access to the application's working directory and any credentials the command needs, such as Git credentials.

## API and operations

- **Management API.** Read the [OpenAPI spec](res/openapi.yaml) or fetch `GET /api/v1/openapi` from a running instance. The spec documents application lifecycle, logs, configuration, job execution and remote node routes.
- **Job presets.** Submit a registered preset to `POST /api/v1/apps/{id}/jobs` with a key that has `jobs:run` for the app. Follow the `Location` header to check the result after `202 Accepted`.
- **Instance operations.** `gopm shutdown` stops the instance. `gopm shutdown --restart` requests a managed restart. Both require an API key with `instance:operate`. Use `gopm update-self --check` to check for an update. The [deployment guide](deploy/README.md) covers service templates, installation of updates and rollback.

## Development and license

Run `go test ./...` to test the project. See the [CI workflow](.github/workflows/ci.yml) for the platform matrix.

GoPM is based on [codeskyblue/gosuv](https://github.com/codeskyblue/gosuv), with distributed management contributions from [ihaiker/distributed-gosuv](https://github.com/ihaiker/distributed-gosuv). It is licensed under the [MIT License](LICENSE).
