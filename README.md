# DataLens CLI

Call DataLens RPC actions from the terminal, explore their arguments offline, and use JSON results in scripts. Switch between Yandex Cloud, Yandex Team, and on-premises installations (including Stackland) with named profiles.

## Quick start

Use the command for your platform to install the latest stable release. To try a published beta, [install a specific version](#install-a-specific-version). You can also [build from source](#build-from-source).

**macOS and Linux**

```sh
curl -fsSL https://github.com/datalens-tech/datalens-cli/releases/latest/download/install.sh | sh
```

**Windows (PowerShell)**

```powershell
([Net.WebClient]::new()).DownloadString('https://github.com/datalens-tech/datalens-cli/releases/latest/download/install.ps1') | Invoke-Expression
```

### Set up a profile

For any installation, start with the same command.

```sh
datalens setup
```

Choose your installation and how to authenticate, then confirm to save and activate the profile. If the CLI is outside your `PATH`, use the full command printed by the installer.

Try `datalens rpc getWorkbook --help` to see which arguments your installation accepts.

## Usage

### Look up and call an action

Your installation’s API specification lists the available RPC actions. For Yandex Cloud, see the [DataLens API reference](https://api.datalens.tech/).

`rpc ACTION --help` shows the action description, arguments, and an example when available. `schema show ACTION` prints the full argument schema as JSON when the catalog includes one. Both read the schema for the selected profile and work offline after the first download.

`setup` and `profiles create` download the OpenAPI document for the CLI’s pinned API version. The CLI fetches it from the profile’s API endpoint without a token. A download failure leaves the profile saved. If the command’s own timeout expires during the download, it exits with a timeout error and you can retry with the saved profile. Run the following to retry, refresh the schema, or initialize an existing profile after upgrading:

```sh
datalens schema update --profile=work
```

Profiles with the same installation type, schema URL, and API version share a local copy. The CLI checks the document’s `info.version` against the API version shown by `datalens version` before saving it. Before an RPC call, the CLI downloads the schema if it is missing or its last successful update was more than 24 hours ago. This includes calls with `--no-validate` and `tenant settings show`. Help and `schema show` continue to use the local copy offline.

A fast refresh is silent. After 5 seconds the CLI prints a progress message to stderr. After 30 seconds it reports a download timeout and continues with the cached schema. A failed update preserves the previous copy. Without one, you can still call an RPC with `--no-validate`. On Cloud profiles, `datalens tenant settings show` works without a cached schema.

```sh
datalens rpc getWorkbook --help
datalens schema show getWorkbook
datalens rpc getWorkbook '{"workbookId":"your-workbook-id"}'
```

Pass the JSON object after the action name. In bash or zsh, wrap it in single quotes so spaces and double quotes reach the CLI intact. On Windows, `rpc ACTION --help` shows commands for both PowerShell and Git Bash. Copy the one for your shell. Omit the object to use `{}`. Existing scripts can still pass the object with `--args`.

Read up to 16 MiB of JSON with `datalens rpc getWorkbook @request.json` (in PowerShell, quote `'@request.json'`). Use `-` to read the object from stdin:

```sh
printf '%s' '{"workbookId":"your-workbook-id"}' | datalens rpc getWorkbook -
```

Before sending a request, the CLI checks the arguments against the selected profile’s schema. On error it shows what to fix and, when available, a minimal example with values you can replace. If the CLI cannot read one action’s schema, it skips that action and keeps the rest of the catalog. You can still call any action missing from a loaded catalog. If your server accepts a field the local schema rejects, pass `--no-validate` for that RPC call. The input must still be a UTF-8 JSON object.

### Profiles and authentication

A profile stores the installation type and endpoints. Create your first profile with `datalens setup` or `datalens profiles create`. The first profile becomes active automatically. Use `--endpoint` for the HTTPS UI address and `--api-endpoint` to override the derived API address.

| Installation type | Default UI | Default API | Credentials |
| --- | --- | --- | --- |
| `cloud` | `https://datalens.ru` | `https://api.datalens.tech` | IAM token and organization ID |
| `yateam` | `https://datalens.yandex-team.ru` | `https://api.datalens.yandex.net` | OAuth token |
| `on-premises` | Supply `--endpoint` | UI address | Bearer token or service account key |
| `stackland` | Supply `--endpoint` | UI address | Bearer token and organization ID |

For scripts, create the profile with flags. Use `profiles activate` to switch between saved profiles. For a custom UI address, supply the installation type. On-premises and Stackland use that address for RPCs. Custom Cloud and Yandex Team profiles default to the UI address plus `/api`.

```sh
datalens profiles create work --installation-type=cloud --organization=your-organization-id --token-cmd='yc iam create-token'
datalens profiles activate work
```

Profile selection order is `--profile`, `DATALENS_PROFILE`, then the active profile. If the configuration omits the active profile, the CLI uses the alphabetically first saved profile. If `DATALENS_PROFILE` names a missing profile, `datalens profiles list` shows the saved profiles with a warning and leaves the selection empty. Cloud and Stackland use the organization saved with `--organization`, or `DATALENS_ORG_ID` if none was saved.

The CLI uses the first configured token source. A profile with a token command or service account uses it even when a token is set in the environment.

1. `--auth-token` for the current call.
2. The selected profile’s token command or service account key.
3. `DATALENS_OAUTH_TOKEN` for Yandex Team profiles only.
4. `DATALENS_TOKEN`.
5. The file named by `DATALENS_TOKEN_PATH`.

The CLI runs a token command directly without a shell. Each `lakehouse jobs` command runs it once per invocation. Other commands run it once per API call. A bare executable name such as `yc` uses `PATH`. When you create a profile with a relative executable path such as `./get-token`, the CLI saves its absolute path. If a v0.1.0 profile already contains a relative helper path, set the first entry of its `tokenCommand` array in `config.json` to the absolute path. Quote arguments containing spaces inside the command string. To select a specific `yc` profile, use e.g. `--token-cmd='yc iam create-token --profile work-cloud'`. The program must exit successfully and print one token to stdout. In text and table modes, its stderr reaches your terminal, so you can follow sign-in instructions. With `--format=json`, the CLI suppresses the helper’s stderr to keep its own errors machine-readable. If the helper fails, the request stops. The CLI never saves the returned token.

Use `profiles list` to find a profile with invalid settings. You can delete that profile or continue using another one. To change a profile’s settings, delete it and create it again. Use `datalens profiles delete work --confirm=yes` in scripts. You can delete any profile, including one named `default`. When you delete the active profile, the first remaining profile in alphabetical order becomes active.

### Scripting

RPC responses go to stdout as indented JSON. Use `--format=json` for compact JSON and structured errors on stderr. The default `--timeout` is 30 seconds for command operations, including the token command and HTTP request. The automatic schema refresh has a separate 30-second allowance. For RPC calls, an explicit `--timeout` covers the entire command, including the refresh. Once the result is ready, a slow stdout reader can finish at its own pace. Interactive setup and the `profiles delete` confirmation wait for your answers unless you pass `--timeout`. For `lakehouse jobs delete`, even an explicit timeout starts after you confirm.

On an HTTP failure, the structured error includes `httpStatus` and, when available, the API’s code, message, and request ID. For example:

```json
{"error":{"code":"API_ERROR","message":"The DataLens API returned HTTP 404.","httpStatus":404,"apiCode":"NOT_FOUND","apiMessage":"Workbook not found","requestId":"req-123"}}
```

Exit codes are `0` for success, `1` for runtime failures, `2` for usage or configuration errors, `3` for authentication failures, and `130` or `143` for SIGINT or SIGTERM.

### Versioning and compatibility

During `0.x`, commands and behavior can change in any release, including patches and betas. Check the release notes for breaking changes and migration examples. Starting with `1.0.0`, we follow Semantic Versioning: patches fix bugs, minor releases add compatible features, and breaking changes require a major release. For example, accepting positional JSON alongside `--args` is compatible. From 1.0 onward, we announce a flag's deprecation in at least one stable release before removing it in a new major version.

The CLI contract covers documented commands, arguments, flags, environment variables, profile and credential selection, exit codes, output streams, and the names, types, and meanings of documented CLI JSON fields and error codes. Scripts should accept additional fields. Help text, error wording, and formatting may change. A successful `datalens rpc` writes the server's JSON value to stdout without a wrapper and preserves numeric precision. DataLens defines the response fields.

Saved profiles carry over across releases, including major upgrades. The CLI migrates settings where possible, preserving the active profile, its endpoints, and its credential source. If a profile needs manual changes, the CLI explains how to recover it.

### Install locations and updates

| Platform | Executable | Directory containing `config.json` |
| --- | --- | --- |
| macOS and Linux | `~/.local/bin/datalens` | `~/.config/datalens` |
| Windows | `%LOCALAPPDATA%\Programs\DataLens\bin\datalens.exe` | `%APPDATA%\datalens` |

On macOS and Linux, setting `XDG_CONFIG_HOME` to an absolute path puts profiles in `$XDG_CONFIG_HOME/datalens`. On all platforms, `DATALENS_CONFIG_DIR` takes precedence and points directly to the directory containing `config.json`. Set `DATALENS_INSTALL_DIR` to change where the installer puts the executable.

Rerun the installer to upgrade to the latest stable release. To install a private release from a checkout, sign in with `gh` and run `sh install.sh` or `.\install.ps1` in PowerShell.

Interactive release builds check for updates at most once a day and print a download link to stderr when an update is available. Stable builds check for stable versions. Beta builds also check for betas. Set `DATALENS_NO_UPDATE_CHECK=1` to disable update checks and notices.

#### Install a specific version

Download the installer from the release you want to test and set `DATALENS_CLI_INSTALL_VERSION` to its tag. To install the first stable release, pin `v0.1.0`.

```sh
curl -fsSL https://github.com/datalens-tech/datalens-cli/releases/download/v0.1.0/install.sh | DATALENS_CLI_INSTALL_VERSION=v0.1.0 sh
```

```powershell
$env:DATALENS_CLI_INSTALL_VERSION = 'v0.1.0'
([Net.WebClient]::new()).DownloadString("https://github.com/datalens-tech/datalens-cli/releases/download/$env:DATALENS_CLI_INSTALL_VERSION/install.ps1") | Invoke-Expression
Remove-Item Env:DATALENS_CLI_INSTALL_VERSION
```

For a private release, sign in with `gh` and use the same variable with the installer from your checkout.

### On-premises

On-premises and Stackland serve RPCs at `<UI endpoint>/rpc/ACTION` and the schema at `<UI endpoint>/api/docs/swagger/3/json/` when the public API is enabled. An API override of `<UI endpoint>/api` uses the same mounted schema route. For other API overrides, the CLI tries `<API endpoint>/3/json/`, then `<API endpoint>/docs/swagger/3/json/` on HTTP 404. If the override equals the UI address and both routes return 404, it tries the mounted schema route.

Profiles created by v0.1.0 retain their saved API address. If your existing on-premises or Stackland profile downloads its schema but RPCs return 404, check `apiEndpoint` in `config.json`. For a deployment serving `/rpc` at the UI root, remove that profile’s `apiEndpoint` field to use the corrected default. Keep an explicitly configured proxy address if it already serves your RPCs.

If you have an access token, set `DATALENS_TOKEN` and create a profile with your installation's UI address.

```sh
datalens profiles create corp --installation-type=on-premises --endpoint=https://datalens.example.com
datalens rpc getWorkbook '{"workbookId":"your-workbook-id"}' --profile=corp
```

For an on-premises service account, provide its ID, key ID, and RSA private key file:

```sh
datalens profiles create automation --installation-type=on-premises \
  --endpoint=https://datalens.example.com --service-account-id=my-service-account \
  --key-id=my-key-id --private-key-file=/path/to/private-key.pem
```

The profile stores the IDs and the file path. When you call an action, the CLI reads the PEM file locally, signs a five-minute JWT, and exchanges it for a bearer token at `<API endpoint>/rpc/exchangeServiceAccountToken`. Use `--api-endpoint` if your API is served at a different address.

Stackland also requires an organization ID. The CLI sends it in `x-dl-org-id` with each request to your deployment.

```sh
datalens profiles create stack --installation-type=stackland --endpoint=https://stack.example.com --organization=your-organization-id
```

### Yandex Team

Export your Yandex Team OAuth token as `DATALENS_OAUTH_TOKEN`. The `yateam` profile type supplies the UI and API addresses automatically. For instructions on obtaining a token, see the [Yandex Team API authentication guide](https://nda.ya.ru/t/TAvihNYX7xMoQm).

```sh
datalens profiles create team --installation-type=yateam
datalens rpc getWorkbook '{"workbookId":"your-workbook-id"}' --profile=team
```

## Development

### Build from source

On macOS or Linux, run these commands from the repository root with Make and the Go version specified in [go.mod](go.mod).

```sh
make build
export PATH="$PWD/bin/$(go env GOOS)-$(go env GOARCH):$PATH"
datalens version
```

Run `make check` for formatting and vet, `make test` for Go tests with the race detector, and `python3 -B scripts/test_install.py` for shell installer tests. CI runs the Go tests on Windows and uses PowerShell to install stable and beta packages and check their embedded versions.

### Create a Lakehouse Job

Select a Cloud profile configured for your DataLens organization. For a manual run, pass an IAM token in `--auth-token`. If you already have an authenticated `yc` profile, you can get a token with `yc iam create-token`.

```sh
datalens lakehouse jobs create --profile=work --auth-token="$IAM_TOKEN" \
  --config=jobs/example.yaml \
  --collection-id=COLLECTION_ID --cloud-environment-id=CLOUD_ENVIRONMENT_ID \
  --name="Example Job"
```

Use `--name` to name the Job and `--description` to add an optional description. The CLI resolves file paths from the YAML file's directory. It packs local Python modules into ZIP archives and uploads only the missing files requested by the API. If uploads are required, the CLI retries creation with the same automatically generated idempotency key.

Module directories are packed recursively, including hidden files such as `.env` and files under `.git`. A symlink encountered inside a module directory makes packaging fail. Keep the files the Job needs in a dedicated directory. For example, this fragment in `jobs/example.yaml` packs `jobs/job_modules/`.

```yaml
env:
  python:
    local-paths:
      - job_modules
```

The command retries temporary failures when submitting Create or polling the operation, within the command timeout. If waiting fails, the error includes the operation ID when available. The default time limit for the entire command is 10 minutes. Use `--timeout` to change it.

You can also use any of the [standard token sources](#profiles-and-authentication), such as a token command configured in the selected profile.

The CLI calls `parseLakehouseJobConfig`, `createLakehouseJob`, and `getLakehouseOperation`. It sends `idempotencyKey` in the Create JSON body. When Create returns HTTP 400 with a typed `FileUploadsRequired` detail, the CLI uploads the requested files and sends the same Create request again.

### Get and list Lakehouse Jobs

Select a Cloud profile configured for your DataLens organization. Get takes the public Job ID returned by Create. Both commands show a table by default. Use `--format=text` for indented JSON or `--format=json` for compact JSON.

```sh
datalens lakehouse jobs get --profile=work --job-id=JOB_ID
datalens lakehouse jobs list --profile=work --collection-id=COLLECTION_ID
```

For Jobs and JobInstances, the default table (`--format=table`) shows times in UTC and uses `-` for missing values. If another page exists, `list` prints `nextPageToken` below the table, even when the current page is empty.

For both Jobs and JobInstances, add `--output FILE` to `get` or `list` to write the result to a file instead of stdout. Errors and diagnostics still go to stderr.

> [!WARNING]
> For Job and JobInstance `get` and `list` commands, `--output FILE` **overwrites an existing file without prompting**. On Unix, the new file has mode `0600` (owner read/write only). Previous permissions are not preserved. If the API request or the write fails, the previous file stays intact.

```sh
datalens lakehouse jobs get --job-id=JOB_ID --format=text --output=job.json
datalens lakehouse jobs instances list --job-id=JOB_ID --format=json --output=runs.json
datalens lakehouse jobs instances list --job-id=JOB_ID --output=runs.txt
```

List returns one page. Pass its `nextPageToken` as `--page-token` with the same collection and page size to continue. An empty page can still have a continuation token. The CLI defaults to 10 Jobs per page. Use `--page-size` to set a value from 1 to 100.

The CLI calls `getLakehouseJob` and `listLakehouseJobs`. List sends `pageSize` as a JSON string. With `--format=text` or `--format=json`, Get prints the full Job object, including its YAML configuration and files, and List prints `jobs` and `nextPageToken`. An empty `nextPageToken` marks the last page.

### Execute a Lakehouse Job

Select a Cloud profile configured for your DataLens organization. Pass the ID of an existing Job (up to 50 characters).

```sh
datalens lakehouse jobs execute --profile=work --job-id=JOB_ID
datalens lakehouse jobs execute --profile=work --job-id=JOB_ID \
  --compute-spec=c2-m8,c4-m16 --arg epochs=5 --arg batch_size=64
datalens lakehouse jobs execute --profile=work --job-id=JOB_ID \
  --env MODE=train --env REGION=eu
datalens lakehouse jobs execute --profile=work --job-id=JOB_ID \
  --input-file data=inputs/new.csv --output-file result=reports/run.csv
datalens lakehouse jobs execute --profile=work --job-id=JOB_ID \
  --docker-image=registry.example.com/team/train:v2 --working-storage-gib=100
datalens lakehouse jobs execute --profile=work --job-id=JOB_ID \
  --graceful-shutdown-signal=SIGTERM --graceful-shutdown-timeout=30s
```

Omit overrides to run with the saved configuration. Pass a comma-separated list to `--compute-spec` to replace the saved compute preferences in the order given. Repeat `--arg NAME=VALUE` to replace individual saved arguments. Values must be nonempty. If you specify the same argument more than once, the last value wins.

Use `--input-file ALIAS=PATH` to replace an existing Job input for this run. Give a path relative to the current working directory that stays inside it. The CLI accepts regular files, including ZIP files, and sends them without unpacking. Repeat the flag for multiple inputs. Only the last path for each alias is read. Other inputs and local Python modules keep their saved configuration.

Use `--output-file ALIAS=PATH` to change the path of an existing Job output for this run. Repeat the flag for different aliases. Lakehouse uses the first path for each alias and keeps the saved paths for other outputs. The separate `--output` flag saves launch IDs with `--async`.

Repeat `--env NAME=VALUE` to add or replace environment variables for this run. Other saved variables keep their values. The last value for each name wins. Use `--env NAME=` to set an empty string. Avoid passing secrets on the command line because they can appear in shell history and process listings.

Use `--docker-image IMAGE` to set or replace the Docker image for this run. Use `--working-storage-gib` to add or replace the extended SSD working storage for this run. Pass a whole number from 10 to 1024 GiB. The saved Job stays unchanged.

Use `--graceful-shutdown-signal` to replace the saved graceful shutdown settings for this run. Pass a signal name or number from the list in `execute --help`. To set the wait after the signal, include `--graceful-shutdown-timeout` with a nonnegative duration such as `30s`. A signal alone leaves the timeout unset, so Lakehouse uses its default of 60 seconds during graceful cancellation. Pass `0s` for no extra wait. The separate `--timeout` flag limits how long the CLI runs.

By default, `execute` shows logs as they arrive, waits for the run to finish and [downloads results](#automatic-result-downloads). On success, it waits for the service to mark the logs as complete so you can see late messages. If the run fails or is cancelled, the CLI stops at the final batch or the first empty batch requested after it learned the outcome. It repeats any earlier request that returned an empty, nonfinal batch after the status changed. [Attach](#attach-to-a-lakehouse-jobinstance) follows the same rules for reading logs.

In text mode, synchronous `execute` prints the JobInstance ID, operation ID, download notices and successful completion to stdout alongside the program's output. Program errors, CLI failures and resume commands go to stderr. To read only the program's stdout, use `stdout.txt` in the [log directory](#local-log-files). With `--format=json`, stdout contains the same array of log records as [instances logs](#read-lakehouse-jobinstance-logs). On success, stderr contains `jobInstanceId` and `operationId` as JSON. A failed or cancelled run, a nonzero program exit code, or a log read error makes the command exit with a nonzero code. If the program receiving logs from stdout closes the pipe early, `execute` and `attach` exit with a nonzero code. The CLI prints a command to resume on stderr.

In a terminal, `execute`, `instances attach` and `instances logs` prefix each line of program output with the local time when the CLI displays it, for example `2026-12-18 17:14:48,462 - Starting training`. This includes replayed lines. Program stderr appears in red unless you set `NO_COLOR=1` or `TERM=dumb`. The CLI skips this formatting for redirected streams, log files and JSON.

Use `--async` to print the JobInstance ID and the operation ID to stdout as soon as they are available, without reading logs. Add `--output FILE` to save them in a new JSON file instead. This option requires `--async`. If the file exists, the CLI stops before starting the run. If the file is removed or replaced while the run starts, the CLI reports both IDs on stderr and leaves the replacement untouched.

```sh
datalens lakehouse jobs execute --profile=work --job-id=JOB_ID --async
datalens lakehouse jobs execute --profile=work --job-id=JOB_ID --async --output=run.json
```

For example, `run.json` could contain `{"jobInstanceId":"instance-1","operationId":"operation-1"}`.

Neither mode has an overall time limit by default. Set `--timeout` to limit the entire command, including authentication. Ctrl+C and timeouts stop the CLI without cancelling the run. If an error or interruption stops log reading early, stderr shows an [attach command](#attach-to-a-lakehouse-jobinstance) with the selected profile, JobInstance ID, and next offset. A partially printed batch may be repeated so you do not miss any messages.

The CLI calls `executeLakehouseJob` with `jobId`, an idempotency key, and any supplied overrides. For each replacement input, it snapshots the local file and sends the alias, path, SHA-256 and size. If the API returns HTTP 400 with a `MissingFilesForExecution` detail, the CLI checks for the requested content even when you omitted `--input-file`. For missing saved files, it looks for regular files at the reported paths inside the working directory. Both size and SHA-256 must match. A local module needs the original ZIP archive. For a module declared as `src/pkg`, the CLI also checks `src/pkg.zip`. For `.`, it checks `job-module.zip`. The CLI stops before uploading if any required content is unavailable.

The CLI uploads the requested snapshots to the signed URLs. Each PUT allows up to five retries for temporary failures, including 30 seconds without progress. After all uploads succeed, the CLI repeats the same launch request with the same key. It stops if the API still needs uploads after that round.

The CLI checks the operation with `getLakehouseOperation` and reads logs with `readLakehouseJobInstanceLogs`. When retrying a launch, the CLI reuses the same request and idempotency key.

For `execute`, `attach`, and `logs`, authentication and each API request have separate 30-second limits. Each request allows up to five retries for temporary failures and five separate retries for HTTP 429. A successful request resets its retry counters. When an HTTP 429 response includes `Retry-After`, the CLI pauses both status checks and log reads for the requested time plus a small random delay. The pause counts toward `--timeout`.

If a request keeps timing out, `API_REQUEST_TIMEOUT` names the affected API call. `TIMEOUT` indicates that authentication or the command as a whole timed out.

In text mode, synchronous `execute` and `attach` report retries on stdout. `instances logs` and `execute --async` send these notices to stderr to keep stdout available for log records and execution IDs. With `--format=json --debug`, diagnostics are part of the JSON result. When `logs` has no continuation or `execute --async` saves the IDs to a file, stderr contains a JSON object with just the `diagnostics` field. If a timeout interrupts this write, check the exit code. The CLI avoids appending a second JSON object to stderr.

The CLI generates a UUID as the idempotency key unless you provide `--idempotency-key=UUID`. The supplied key must be a UUID in the hyphenated 8-4-4-4-12 format. If a request may have been accepted but the CLI cannot confirm it and has no operation ID, the error includes the key (`idempotencyKey` in JSON). Synchronous `execute` also records this key and retry instructions in `log.txt`. Retry with the same profile, Job ID, and overrides, and pass the reported key with `--idempotency-key`. Once the operation ID is known, the CLI includes it in any error while checking the result. Use a new key for each independent launch.

### Automatic result downloads

After the run and log reading finish, synchronous `execute` and `instances attach` download available output files to your current working directory. For example, `results/report.csv` is saved under `./results/`. The CLI downloads available results even if the program returned a nonzero exit code, then reports that failure. The CLI skips downloads for `--async`, an interrupted wait or a log read error.

`execute` uses the links in the completed operation response. An operation error provides no links. `attach` uses the output files listed in the final JobInstance response, including available results of failed or cancelled runs. It requests download links only when there are output files. The log offset does not affect which files are downloaded.

Files are downloaded smallest first, up to 1 GiB in total. The CLI verifies the size and SHA-256 of each download. When Lakehouse compresses an output directory as a ZIP archive, the CLI extracts it at the declared path. The combined size of extracted and uncompressed files is also limited to 1 GiB.

> [!WARNING]
> Synchronous `execute` and `instances attach` **replace existing regular files without prompting**, including files edited while the download is in progress. The CLI writes to a temporary location and replaces the destination only after size and SHA-256 verification. On Unix, downloaded files have mode `0600` (owner read/write only), even when replacing a shared or executable file. A failed transfer leaves the local file intact.

The CLI skips active log files, files used for redirected stdout or stderr, hidden paths, symlinks and existing destinations for ZIP extraction. If several outputs map to the same local path (ignoring case), the CLI keeps the first successful download and warns about each conflict.

If Object Storage sends no data for 30 seconds, the CLI warns and moves on to the next file. Each new chunk resets this timer. The timer does not limit job execution or local ZIP extraction.

If `--timeout` or Ctrl+C stops a download, stderr and `log.txt` list the files already saved and any warnings, including the interrupted transfer. With `--format=json`, the error response on stderr includes `downloads.files` and `downloads.warnings` when available.

If `--timeout` or an interruption stops a download after the job has failed, stderr and `log.txt` report both failures. With `--format=json`, `error` describes the interruption and `executionError` contains the job failure.

Skipped files and download failures produce warnings and leave the program outcome unchanged. To retrieve files separately, use `instances download-files --output-dir=DIR`. With `--format=json`, stdout remains the log array and the success summary on stderr includes `downloads.files` and `downloads.warnings` when applicable.

### Get and list Lakehouse JobInstances

Select a Cloud profile whose API exposes Lakehouse JobInstance actions. Get takes the JobInstance ID returned by Execute. List takes the ID of the parent Job. Both commands show a table by default. Use `--format=text` for indented JSON or `--format=json` for compact JSON.

```sh
datalens lakehouse jobs instances get --profile=work --job-instance-id=JOB_INSTANCE_ID
datalens lakehouse jobs instances list --profile=work --job-id=JOB_ID --page-size=20
datalens lakehouse jobs instances list --profile=work --job-id=JOB_ID \
  --page-size=20 --page-token="$NEXT_PAGE_TOKEN" --format=json
```

List returns one page and defaults to 10 JobInstances. Use `--page-size` to set a value from 1 to 100. Pass a nonempty `nextPageToken` as `--page-token` with the same Job ID and page size to continue, even when `jobInstances` is empty. An empty token marks the last page.

The CLI calls `getLakehouseJobInstance` with `jobInstanceId`. It calls `listLakehouseJobInstances` with `jobId`, a JSON string for `pageSize`, and `pageToken` when supplied. With `--format=text` or `--format=json`, Get prints the full JobInstance object, including its state, configuration, and file metadata, and List prints `jobInstances` and `nextPageToken`.

### Read Lakehouse JobInstance logs

Use the JobInstance ID returned by Execute. By default, the command reads from the beginning. It calls `readLakehouseJobInstanceLogs` until it receives an empty batch or prints the final batch. The run can still be active when the command exits.

```sh
datalens lakehouse jobs instances logs --profile=work --job-instance-id=JOB_INSTANCE_ID
```

If more logs may appear, the command prints the last received offset and the offset to use when reading logs again. This message goes to stderr and appears only if the command read at least one record. For example, after record 42 it prints `Last offset: 42. Continue with --offset=43.` The starting offset is inclusive, so `--offset=42` would print record 42 again.

```sh
datalens lakehouse jobs instances logs --profile=work --job-instance-id=JOB_INSTANCE_ID --offset=43
```

In text mode the CLI sends the program's standard output to stdout and its standard error to stderr. The CLI adds a newline to each record that does not already end in one. It preserves spaces and existing line breaks. By default, `instances logs` sends file records and unrecognized streams to stderr. With `--log-dir`, system messages and resource statistics go to [local log files](#local-log-files) instead.

With `--format=json`, the CLI writes all records to stdout as one JSON array in the order received. Each record stores the message as a list of bytes in `content.data`. For example, `[79,75,10]` represents `OK` followed by a newline. When there is a continuation, stderr contains the two offsets as JSON, such as `{"lastOffset":"42","nextOffset":"43"}`.

The exit code reports whether reading succeeded. It does not report the run's status. The CLI retries temporary read errors at the same offset. If reading fails after printing records, stderr shows where to resume with `--offset` or `error.nextOffset` in JSON. Interrupting a write can leave an incomplete JSON array.

There is no overall time limit by default. Each request for a log batch has a 30-second limit. Set `--timeout` to limit the entire command, including authentication. Ctrl+C stops local reading and leaves the JobInstance running.

### Local log files

Synchronous `execute` and `instances attach` save logs as they arrive. By default, each invocation creates a private temporary directory and prints its path to stdout in text mode. Use `--log-dir DIR` to choose the directory. In JSON mode, specify the directory if you need to locate the files later.

The CLI **appends to existing log files**. Use a separate directory for each run. To resume, use the same directory and the next `--offset`. Rereading an offset duplicates those records in the files. If the CLI suggests an `attach` command on stderr, it also saves the command and any incomplete-log warning in `log.txt`. Logs can contain sensitive data.

```sh
datalens lakehouse jobs execute --job-id=JOB_ID --log-dir=./first-run
datalens lakehouse jobs instances attach --job-instance-id=JOB_INSTANCE_ID --offset=43 --log-dir=./first-run
datalens lakehouse jobs instances logs --job-instance-id=JOB_INSTANCE_ID --log-dir=./snapshot
```

| File | Contents |
| --- | --- |
| `stdout.txt` and `stderr.txt` | The program's output and errors, also shown in text mode |
| `system.log` | Timestamped system messages |
| `docker_stats.tsv` and `gpu_stats.tsv` | Resource statistics when available |
| `log.txt` | CLI messages, system messages and both program streams with timestamps and source tags |

In text mode, synchronous `execute` and `attach` write CLI notices to both stdout and `log.txt`. System messages and statistics go to files only. `stdout.txt` and `stderr.txt` contain only the program's own streams. JSON output still includes every original record. `instances logs` writes files only with `--log-dir`. `execute --async` does not read logs and rejects this flag.

### Attach to a Lakehouse JobInstance

Use `attach` to watch an existing run and [download its results](#automatic-result-downloads) without starting another run. Pass the JobInstance ID from `execute`. The command reads from the beginning by default. To resume after an interruption or a read error, use the command printed to stderr by `execute` or `attach`.

```sh
datalens lakehouse jobs instances attach --profile=work --job-instance-id=JOB_INSTANCE_ID
datalens lakehouse jobs instances attach --profile=work --job-instance-id=JOB_INSTANCE_ID --offset=43
```

The second command starts at offset 43, including that record. If you interrupt a batch, the resume command starts at the beginning of that batch, so you may see some records again. Ctrl+C stops the CLI and leaves the run alone. Use `--timeout` to limit the entire command. There is no overall time limit by default.

The CLI reads logs with `readLakehouseJobInstanceLogs` and checks the status with `getLakehouseJobInstance` in parallel. Each request has a 30-second limit. The CLI retries temporary log read errors at the same offset, even after the run ends. Both `execute` and `attach` check status every 3 seconds. After consecutive empty batches they wait 3, 6, then 12 seconds between log reads. New records reset the delay. Both requests share a rate limit, including when several batches are ready at once. Use [instances logs](#read-lakehouse-jobinstance-logs) to stop at the first empty batch.

- On `SUCCESS`, the CLI waits for the final log batch and exits with code 0. If the service never marks the logs as complete, the CLI keeps waiting.
- On `ERROR` or `CANCELLED`, the CLI prints the remaining available records and exits with code 1. If it reaches an empty batch before the service marks the logs as complete, it warns that more records may arrive and shows how to resume.

Like synchronous `execute`, `attach` saves [local log files](#local-log-files) and prints the program’s stdout and stderr in text mode. In text mode, the CLI prints the JobInstance ID, download notices and success message to stdout. Failures and resume commands go to stderr. With `--format=json`, stdout contains one array of records. On success, stderr contains the JobInstance ID and status, plus `downloads` when there are saved files or warnings. For a failed or cancelled run, `error.status` contains `ERROR` or `CANCELLED`. When the service provides a reason that is safe to display, the CLI includes it in the text error or in `error.apiMessage`.

If reading logs also fails, `error` describes the read failure and `executionError.status` holds the run status. The reason for the failed or cancelled run appears in `executionError.apiMessage` when available. If the CLI stops before it learns the outcome, it omits the run status.

### Cancel a Lakehouse JobInstance

Select a Cloud profile whose API exposes Lakehouse JobInstance actions. Pass the JobInstance ID returned by Execute. The default requests immediate termination. Use `--graceful` to apply the run's configured signal and timeout. If the run has no graceful shutdown configuration, the service requests immediate termination.

```sh
datalens lakehouse jobs instances cancel --profile=work --job-instance-id=JOB_INSTANCE_ID
datalens lakehouse jobs instances cancel --profile=work --job-instance-id=JOB_INSTANCE_ID --graceful
```

The CLI sends `cancelLakehouseJobInstance` once with `jobInstanceId` and includes `graceful: true` when requested. A successful response acknowledges the request. With `--format=json`, the CLI prints `jobInstanceId` and `accepted: true`. Check the original Execute operation for the result:

```sh
datalens rpc getLakehouseOperation --profile=work '{"operationId":"OPERATION_ID"}'
```

Use `datalens lakehouse jobs instances get --profile=work --job-instance-id=JOB_INSTANCE_ID` to inspect the run's status.

A lost response, timeout, or Ctrl+C while sending the request can leave its outcome unknown. Check the run's status before trying again. A repeated request can still be accepted while cancellation is in progress. A run that has already finished rejects cancellation.

### Download a Lakehouse JobInstance's files

Pass the JobInstance ID returned by Execute. By default, the command downloads saved output files. Use `--with-logs` to include saved logs and `--with-diagnostics` to include diagnostic files.

```sh
datalens lakehouse jobs instances download-files --job-instance-id=JOB_INSTANCE_ID --output-dir=./run-files
datalens lakehouse jobs instances download-files --job-instance-id=JOB_INSTANCE_ID --output-dir=./run-files --with-logs --with-diagnostics
```

The CLI calls `getLakehouseJobInstance` for file metadata and `downloadLakehouseJobInstanceFiles` for links to the selected files. It keeps directories under the destination, so `/first/report.csv` is saved as `first/report.csv`. Saved logs such as `stdout.log` go in the destination directory. If a generated ZIP name conflicts with another destination, the CLI adds a suffix such as `-2` and prints a warning. The CLI verifies file size and SHA-256 and refuses to overwrite existing files. The default timeout is 10 minutes.

With `--format=json`, the result includes `jobInstanceId`, `outputDir`, the saved paths in `files`, and any skipped paths in `unavailableFiles`. The CLI warns on stderr when some files are unavailable and exits with an error when none of the selected files are available. When the selected categories are empty, it succeeds with an empty file list.

### Delete a Lakehouse JobInstance

Select a Cloud profile configured for your DataLens organization and pass the ID returned by Execute. You can delete a run after it succeeds, fails, or is cancelled. Deletion requires access to the DataLens instance and delete permission on the parent Job. Once deleted, the run, its logs, and its output files are inaccessible through the JobInstance API.

```sh
datalens lakehouse jobs instances delete --profile=work --job-instance-id=JOB_INSTANCE_ID
datalens lakehouse jobs instances delete --profile=work --job-instance-id=JOB_INSTANCE_ID --confirm=yes --format=json
```

Omit `--confirm=yes` to confirm interactively. The flag is required in non-interactive mode and with `--format=json`. The timeout starts after confirmation and defaults to 10 minutes. Use `--timeout` to change it.

The CLI calls `deleteLakehouseJobInstance` once with `jobInstanceId` and polls `getLakehouseOperation` if deletion is still in progress. It reports success after the operation finishes, printing the deleted ID as text or `jobInstanceId` and `operationId` in JSON. Errors include the operation ID once available and the operation error code when returned by the API.

A timeout or interruption stops the CLI's wait while an accepted deletion can continue on the server. If you have the operation ID, check its status:

```sh
datalens rpc getLakehouseOperation --profile=work '{"operationId":"OPERATION_ID"}'
```

If you lose the response before receiving an operation ID, the deletion may still be in progress. With read permission on the parent Job, you can check whether the run is still visible using `datalens lakehouse jobs instances get --profile=work --job-instance-id=JOB_INSTANCE_ID`. A visible run may already be pending deletion. The API can return the same permission error for a missing or deleted run and for a run you cannot access.

### Delete a Lakehouse Job

Select a Cloud profile configured for your DataLens organization. Pass the ID of an existing Job (up to 50 characters).

You can delete a Job only after all of its runs have finished. **Once you delete the Job, all of its runs become inaccessible.**

```sh
datalens lakehouse jobs delete --profile=work --job-id=JOB_ID --confirm=yes
```

Omit `--confirm=yes` to confirm interactively. The flag is required in non-interactive mode and with `--format=json`.

The command reports success only after deletion finishes. It prints the deleted Job ID as text or both `jobId` and `operationId` in JSON. Errors during the wait include the operation ID if available. If the operation fails, the CLI also reports the API operation error code when available (`operationErrorCode` in JSON). The timeout starts after confirmation and defaults to 10 minutes. Use `--timeout` to change it. A timeout or interruption stops the CLI's wait and does not cancel an accepted deletion.

The CLI calls `deleteLakehouseJob` once with `jobId`. If the operation is pending, the CLI polls `getLakehouseOperation` until the operation finishes.

If the connection drops before you receive a response, the server may have accepted the deletion. Check the Job with `datalens lakehouse jobs get --profile=work --job-id=JOB_ID` before retrying. The API can return `403 Permission denied` both when the Job is gone and when you lack access.

### Download a Lakehouse Job's files

Select a Cloud profile configured for your DataLens organization and pass the Job ID returned by Create. The CLI saves the Job's YAML and restores its input files and local modules under the destination directory.

```sh
datalens lakehouse jobs download-files --job-id JOB_ID --profile=work --output-dir ./job-files
```

The CLI saves inputs at their paths relative to the YAML file. For example, an input declared as `data/report.csv` is saved as `./job-files/data/report.csv`. It restores packed modules to their declared paths, so `src/pkg` becomes `./job-files/src/pkg/`. A local path ending in `.zip`, such as `libs/pkg.zip`, is saved as a ZIP file. Use a name without `.zip` for a module directory if you want to restore its contents as a directory. A module declared as `.` is restored into the destination directory.

Edit the saved `job_config.yaml` and pass it to Create. If another file occupies that name, use the configuration filename reported by the command, such as `job_config-2.yaml`. The YAML retains its original contents. For a configuration with absolute paths or paths outside the YAML directory, edit those paths before running Create.

```sh
datalens lakehouse jobs create --profile=work --config ./job-files/job_config.yaml \
  --collection-id=COLLECTION_ID --cloud-environment-id=CLOUD_ENVIRONMENT_ID \
  --name="Restored Job"
```

The CLI downloads up to three files at a time and verifies each download's size and SHA-256. It protects existing files and reports conflicts when restored files with different contents share a destination. If a transfer fails, it stops the other transfers and removes incomplete files. Completed files remain on disk. Use `--timeout` to change the 10-minute limit for the entire command.

With `--format=json`, the result includes `jobId`, `outputDir`, the YAML path in `configFile`, restored file paths in `files`, and skipped Job paths in `unavailableFiles`. The CLI warns on stderr when some files are unavailable and exits with an error when the Job has files but none are available.

### Architecture

- [cmd/datalens](cmd/datalens) is the process entry point. [internal/cli](internal/cli) defines the Cobra commands and passes the selected profile and command timeout to the API client.
- [internal/config](internal/config) stores profiles and resolves endpoints. [internal/api](internal/api) obtains the token and sends the RPC request. Each request carries the API version pinned in [internal/buildinfo](internal/buildinfo) in the `x-dl-api-version` header. `datalens version` displays it.
- [internal/schemacache](internal/schemacache) downloads and stores each installation’s RPC catalog. [internal/rpchelp](internal/rpchelp) uses the selected catalog for action help, schema lookup, argument validation, and minimal examples.

### Release builds

`make build-all` builds macOS (arm64, amd64), Linux (amd64, 386), and Windows (amd64, 386). To build one target, run e.g. `make build TARGET=darwin/amd64`. Binaries go to `bin/<os>-<arch>/`.

To prepare a stable release, open **Actions → Draft release → Run workflow**, select `main`, and leave the version blank. The workflow reads the subjects of the squash commits (the PR titles) since the highest published stable release on `main` and takes the largest applicable bump. A `fix` or `perf` bumps the patch, a `feat` bumps the minor, and `!` before the colon bumps the major (the minor during `0.x`). A `BREAKING CHANGE` footer in a commit body does not count. Reverted PRs do not count if the revert keeps GitHub’s `Revert "<PR title>"` title. If no commit calls for a release, the workflow finishes without creating a draft. A pending stable draft blocks a new one, so publish or delete it first.

Enter an explicit version without the `v` for a beta such as `0.2.0-beta.1`, when no published stable release is on `main` yet, or to override the calculated version. Moving to a new DataLens API major always requires a new CLI major, including during `0.x`. The calculated version does not follow this rule, so enter the next CLI major explicitly for such a release. For example, if CLI `1.4.2` uses API v3, the first release targeting API v4 is CLI `2.0.0` or a beta of that version.

The workflow builds the CLI from the current `main` commit and prepares a draft GitHub Release for that commit. Publishing the draft creates the tag, so a repository admin must publish it. Pushing a tag such as `v0.1.0` yourself prepares the same draft for the tagged commit. Beta versions mark the draft as a prerelease. Review the attached archives, installers, and `SHA256SUMS` before publishing the draft.

To package and verify the same files locally, run the following with Python 3 installed. The files go to `dist/0.1.0/`.

```sh
make dist VERSION=0.1.0
make verify-dist VERSION=0.1.0
```

[Contributing](CONTRIBUTING.md) · [Apache 2.0 license](LICENSE)
