# Cognitive3D Upload Tools

`cognitive3d-cli-upload` is a single command-line program for Windows, macOS and Linux that uploads 3D scenes, dynamic objects and egocentric (session replay) models to the Cognitive3D platform. It checks your files locally before it sends anything, works in scripts and CI, and can print machine-readable JSON.

## Installation

### macOS

```bash
brew tap cognitivevr/tap && brew install --cask cognitive3d-cli-upload
```

### Windows

1. Download `cognitive3d-cli-upload_<version>_Windows_x86_64.zip` (or `_arm64.zip`) and `cognitive3d-cli-upload_<version>_checksums.txt` from the [GitHub release](https://github.com/CognitiveVR/c3d-upload-tools/releases).
2. Compare the zip's sha256 with its line in the checksums file, in PowerShell with `Get-FileHash` or in a command prompt with `certutil`:

   ```powershell
   Get-FileHash .\cognitive3d-cli-upload_<version>_Windows_x86_64.zip -Algorithm SHA256
   ```

   ```bat
   certutil -hashfile cognitive3d-cli-upload_<version>_Windows_x86_64.zip SHA256
   ```

3. Extract the zip and add the folder holding `cognitive3d-cli-upload.exe` to your `PATH`.

The Windows binary is unsigned in 2.0.0, so the first launch shows a SmartScreen "unknown publisher" prompt. That is expected: choose "More info", then "Run anyway".

### Linux

Download `cognitive3d-cli-upload_<version>_Linux_x86_64.tar.gz` (or `_arm64.tar.gz`) and the checksums file from the release, then verify and extract:

```bash
sha256sum --ignore-missing -c cognitive3d-cli-upload_<version>_checksums.txt
sudo tar -xzf cognitive3d-cli-upload_<version>_Linux_x86_64.tar.gz -C /usr/local/bin cognitive3d-cli-upload
```

### Build from source

Requires Go 1.26.10 or newer; an older `go` command downloads that toolchain on first use.

```bash
make build
./cognitive3d-cli-upload version
```

Or install it with `go install`. The binary is then named `c3d-upload-tools`, after the module, and `version` reports `0.0.0-dev`, because `go install` skips the release build flags:

```bash
go install github.com/cognitivevr/c3d-upload-tools/v2@latest
```

## Quick start

Create a developer API key in the Cognitive3D dashboard under Settings, "Manage developer key", and export it:

```bash
export C3D_DEVELOPER_API_KEY=your_api_key
```

Check the key and see which project it belongs to:

```bash
cognitive3d-cli-upload auth verify
```

Upload a scene. The directory holds one `.glb` (or `scene.gltf` plus `scene.bin`), its textures and `screenshot.png`, either beside the model or in a `screenshot` subdirectory as the Unity SDK exports it. A new scene needs a name; pass `--scene-id` to add a new version to an existing scene instead:

```bash
cognitive3d-cli-upload scene upload --scene-dir ./my-scene --scene-name "My Scene"
```

A scene id set in `C3D_SCENE_ID`, `.env` or the config file also counts, so `scene upload` then adds a new version to that scene and says so on stderr. Unset it to create a new scene.

Upload a dynamic object. The directory holds `<name>.glb` (or `<name>.gltf` plus `<name>.bin`), its textures and `cvr_object_thumbnail.png`. The object is merged into `<scene id>_object_manifest.json` in the current directory:

```bash
cognitive3d-cli-upload object upload --scene-id <scene-id> --object-dir ./my-object --object-filename cube
```

After the files, the command uploads the object's own manifest entry when the version does not list the object with this mesh yet, so a new object appears in the dashboard at once. An object the version already lists keeps the scale and position the dashboard holds: a re-export under a new mesh name changes only the row's mesh, and those values are copied into the local manifest entry when it is created, so a later `object manifest upload` does not replace them with defaults. Without `--object-id`, the id is taken from the local manifest entry for the mesh, else from the version's existing object for that mesh, so re-uploading files from a clean checkout does not create a second object; when the local entry and the version disagree on the id for a mesh, the local entry wins and a warning says the dashboard will show both. Pass `--manifest <path>` to merge into a different manifest file. Pass `--upload-manifest=false` to skip the entry upload and the lookup. To push edited scales and positions, upload the whole file as a separate step:

```bash
cognitive3d-cli-upload object manifest upload --scene-id <scene-id>
```

After the manifest upload, the CLI lists the version's objects and warns about any that have no files. If that listing fails, the manifest is still uploaded: the command warns, exits 0, and the JSON result has `objectsWithoutFiles` set to `null`.

List the objects of the latest version. `--write-manifest` saves the list as `<scene id>_object_manifest.json`, replacing that file, and `--write-list` saves the raw list as `<scene id>_object_list.json`:

```bash
cognitive3d-cli-upload object list --scene-id <scene-id>
```

Upload an egocentric model into the `head` slot and wait for it to be optimized:

```bash
cognitive3d-cli-upload ego upload --scene-id <scene-id> --slot head --ego-dir ./my-head --wait
```

Every upload command accepts `--dry-run`, which validates the files and prints the request plan without contacting the gateway:

```bash
cognitive3d-cli-upload scene upload --scene-dir ./my-scene --scene-name "My Scene" --dry-run
```

Every upload command also accepts `--check`, which runs the local validation, then asks the gateway to check the file list without uploading anything. It cannot be combined with `--dry-run`:

```bash
cognitive3d-cli-upload scene upload --scene-dir ./my-scene --scene-name "My Scene" --check
```

Replace the screenshot of an existing version with `--file` (the latest version unless `--version` is given):

```bash
cognitive3d-cli-upload scene screenshot --scene-id <scene-id> --file screenshot.png
```

Empty an egocentric slot, reverting session replay to the bundled model; `--yes` skips the confirmation prompt:

```bash
cognitive3d-cli-upload ego delete --scene-id <scene-id> --slot head --yes
```

Other commands: `scene list`, `scene show`, `ego list`, `version` and `completion`. Run any command with `--help` for its flags.

## What goes in each directory

| Command | Required files | Optional files |
| --- | --- | --- |
| `scene upload` | One `.glb` of any name, or `scene.gltf` plus `scene.bin`, named exactly so in lower case; `screenshot.png` (beside the model, else in `screenshot/`) | Textures (`.png`, `.jpg`, `.jpeg`, `.webp`), `settings.json` |
| `object upload` | `<name>.glb`, or `<name>.gltf` plus `<name>.bin`; `cvr_object_thumbnail.png` | Textures (`.png`, `.jpg`, `.jpeg`, `.webp`) |
| `ego upload` | The model and its `.bin` files | `.png`, `.jpg` and `.webp` images, one `ego.json` |
| Any of the three, OpenUSD | One `.usd`, `.usda`, `.usdc` or `.usdz` at the top level, plus the scene's `screenshot.png` or the object's `cvr_object_thumbnail.png` | Every other file in the directory tree, at any depth: layers, textures, `ego.json` |

`settings.json` is built in memory from the existing file and the scene name, sent with the upload, and written into the scene directory only after the upload succeeds. Its `sdkVersion` is `cli-go-v<version>`. Before sending anything, `scene upload` checks that it can create a file in the directory; if not, it exits 4 without starting the upload. On Windows a read-only `settings.json` blocks the upload the same way, because it cannot be replaced there; elsewhere it is replaced. A dry run skips that check and writes nothing. If the write still fails after the gateway accepted the upload, the CLI warns and carries on. A `settings.json` that is a link or not a regular file is refused, and a leading UTF-8 byte order mark in it is ignored.

`.DS_Store`, `Thumbs.db`, `desktop.ini` and other hidden files are skipped without a warning.

The CLI warns about any file of 500 MB or more and about an upload of 2 GiB or more, and refuses an upload over 3 GiB, the gateway's limit per request. A large upload can legitimately take a long time because the gateway converts every file before it answers; there is no client-side response timeout unless you set `--timeout`.

The model check refuses a `.gltf` that starts with a UTF-8 byte order mark, which glTF forbids, and a `.bin` shorter than the `byteLength` its `.gltf` declares. A `.bin` longer than its `byteLength` is a warning: the extra bytes are uploaded but unused. The JSON chunk of a `.glb` may be at most 64 MB.

### OpenUSD assets

A directory with a `.usd`, `.usda`, `.usdc` or `.usdz` file anywhere in it is uploaded as an OpenUSD asset: every file below the directory is sent, with its path relative to the directory, so layers in subdirectories keep their references. Exactly one USD file sits at the top level, the root; a `.glb`, `.gltf` or `.obj` beside it is refused. Hidden and system files are skipped, and links are skipped with a warning. The CLI checks the file list before the first request: at most 20,000 files, paths of at most 252 characters without `..`, `\`, a leading or trailing slash, control characters, `~ < > " ? # %` or characters outside Latin-1, no empty file, no two files whose names differ only by case, no `.gz` file, no top-level `conversion.json`, `conversion.log`, `settings.json`, `ego.json` or `cvr_object_thumbnail.png` in the list (the scene's `settings.json` and screenshot and the object's thumbnail are sent apart, and an ego's `ego.json` is listed as one of its files). It also reads each USD file's first bytes: a `.usda` starts with `#usda`, a `.usdc` with `PXR-USDC`, and a `.usdz` is a zip archive whose entries are stored uncompressed. Every problem is listed on stderr, with a code, and the command exits 4.

The gateway decides how it takes the upload. A small asset goes in one request, as a glTF one does. A scene or object with more than 1,000 files, more than 1 GiB in all or one file over 500 MiB is uploaded in batches: the CLI starts the upload, sends the files in batches of the size the gateway recommends with `--parallel` batches in flight at once (3 by default), and the gateway converts the asset when the last file has arrived. The result then carries `uploadId` and `batches`, and `flow` says `single` or `batched`. A batched scene upload does not wait for the new version to appear; it sets the screenshot and writes `settings.json` once every file is stored. A batched object upload carries no thumbnail. Egocentric models are never batched. The 3 GiB limit per request does not apply to a batched upload.

A batch the gateway could not take for the moment is sent again, honouring its `Retry-After`. When a batch is refused or the upload is interrupted, the error names the upload id; run the same command again with the files untouched and the gateway continues from what it stored. The CLI keys that continuation on each file's path, size and modification time, so a file edited since starts a fresh upload instead, and running the same command again after the upload completed exits 1 with `upload_already_completed`, as nothing would be sent. A file list the gateway refuses comes back as exit 4 with one line per problem, and as `errors` in the JSON error record with the gateway's `code`.

## Configuration

Every setting is resolved in this order, first match wins:

1. The command-line flag.
2. The environment variable.
3. A `.env` file in the working directory.
4. `~/.cognitive3d/upload.yaml` (or the file named by `--config`).

| Setting | Flag | Variable |
| --- | --- | --- |
| Developer API key | `--api-key` | `C3D_DEVELOPER_API_KEY` |
| Scene id | `--scene-id` | `C3D_SCENE_ID` |
| Environment, `prod` or `dev` | `--env` | `C3D_DEFAULT_ENVIRONMENT`, then `C3D_ENV` |
| Gateway base URL override, including the API version path, for example `https://data.c3ddev.com/v0` | `--gateway-url` | `C3D_UPLOAD_GATEWAY_URL` |
| Color off | none | `NO_COLOR` |

The environment defaults to `prod`. The config file holds `default_environment`, plus `developer_api_key` and `scene_id` under `production:` and `development:`:

```yaml
default_environment: prod
production:
  developer_api_key: your_prod_key
  scene_id: your_scene_id
development:
  developer_api_key: your_dev_key
```

The key is required only when a command is about to talk to the gateway, so `--dry-run` and local validation work without one. Keep the key out of version control; `.env` is git-ignored here. A `.env` that is not a regular file, such as a Python virtualenv directory, is ignored.

Flags also accept the old underscore spellings, so `--scene_dir` and `--dry_run` still work in existing scripts.

## Output and exit codes

stdout carries only the result of the command. Logs, warnings and errors go to stderr as `[YYYY-MM-DD HH:MM:SS] [LEVEL] message`, so output can be piped safely. `--verbose` adds debug lines and `--quiet` hides informational ones.

With `--format json`, a command prints exactly one JSON object or array on stdout, and stderr carries one JSON record per line. An error record looks like `{"level":"error","message":"...","error":"<code>","hint":"...","status_code":401}`; `hint` holds the steps to fix it or the command to check with, and is left out when there is none. When the gateway answers a JSON error, the record also carries its `code` (for example `INVALID_FILES`) and, for a refused file list, `errors`, one object with `code`, `path` and `message` per problem, and `errors_truncated` when the gateway listed only the first of them.

| Code | Meaning |
| --- | --- |
| 0 | Success. |
| 1 | General failure: server error, network error, interrupted upload, ambiguous scene version. |
| 2 | Authentication failure: invalid or expired key, or 403. |
| 3 | Not found: the scene or resource does not exist or is outside the key's project. |
| 4 | Validation or usage error: no API key configured, bad flags, a missing file, a model that fails the checks, an upload over 3 GiB, a file list the gateway refuses. |

`--timeout <duration>` (for example `--timeout 2h`) bounds a whole command; a negative value is a usage error. Ctrl-C cancels it cleanly.

## Scene versions

Each `scene upload` to an existing scene creates a new version. The CLI reads the latest version number before the upload and waits for the next one to appear, and prints that number as the new version. If more than one new version appears while the upload runs, it cannot tell which one is its own, so it lists the candidate numbers, prints no version number, and exits 1; check with `scene show`. Once it sees one new version, it polls once more to confirm that no second one follows. If the new version is not visible within 30 seconds, the command also exits 1 and prints the `scene show` command to check; `settings.json` has already been written by then. The 30 seconds bound every request of the wait, including retries and any `Retry-After` the gateway asks for.

Objects, manifests and egos belong to a version. After a new version, upload them again; the CLI warns about this each time. Commands that take `--version` use the latest version when it is omitted.

## Egocentric models

`ego upload` fills one slot (`head`, `controller_left`, `controller_right` or a custom key) from a directory of a model, its `.png`, `.jpg` and `.webp` images and an optional `ego.json`. An OpenUSD model is sent with its whole directory tree, and the gateway stores its root as `<slot>.<extension>`. `ego list` shows each slot with its file count and whether it is optimized, and `ego delete` empties a slot so session replay falls back to the bundled model.

`--wait` polls every 5 seconds for up to 120 seconds and reports whether the gateway marked the model optimized. Running out of time is not an error: small models may never be marked optimized, so a `false` answer is normal for them. `--timeout` bounds the whole command, including the wait, so a long `--wait` needs a longer `--timeout` or none. The 120 seconds also bound each poll and its retries. When a poll fails, or `--timeout` or Ctrl-C cuts the wait short, the model is already uploaded: the command prints the upload result, exits 1 with a message that starts "The model was uploaded; checking optimization failed", and names `ego list --scene-id <id>` to check on it.

`ego delete` asks for confirmation unless `--yes` is passed. Declining deletes nothing and exits 0; with `--format json` it prints the delete result with `deleted` false and `existed` null.

## Troubleshooting

Expired key (exit 2): the CLI prints the rotation steps. Open the dashboard, go to Settings, "Manage developer key", generate a new key and update `C3D_DEVELOPER_API_KEY`. Run `cognitive3d-cli-upload auth verify` to confirm it.

"The upload may still have completed": the connection dropped, or the command timed out or was interrupted, after the files were sent. The gateway may have finished the job. A server error (5xx) answered after the files were sent carries the same "Check with" advice; a 4xx means the gateway rejected the upload and created nothing. Check with the command the message names before retrying: `cognitive3d-cli-upload scene list` after a scene upload, because a retry creates another version; `object list --scene-id <scene-id>` or `ego list --scene-id <scene-id>` after an object or ego upload, which a retry replaces with the same content.

Scene not found (exit 3): the gateway answers an unknown scene and a scene from another project the same way. Both the plain id and the `p<projectId>-<uuid>` form are accepted. Run `cognitive3d-cli-upload scene list` to see the scenes this key can reach, and `auth verify --scene-id <id>` to test one id. Check that the key belongs to the right project and `--env`.

Model check failures (exit 4): textures must be `.png`, `.jpg`, `.jpeg` or `.webp`. Other files in the directory are skipped with a warning naming each one, and the upload is refused if the model references a skipped file or a file that is not in the directory. A `.glb` must be valid glTF 2.0 with no external references, and a scene directory holds either one `.glb` or `scene.gltf` plus `scene.bin`, never both. The `.gltf` and `.bin` names are exact: rename `Scene.gltf` or `scene.BIN` to `scene.gltf` and `scene.bin`. Symlinks are not uploaded, and a file replaced by a link between the check and the upload is refused.

## Legacy tools

The bash scripts and the PowerShell module still ship in this release but are deprecated: they print a banner and are removed in 3.0. See the [migration guide](docs/migration-2.0.md) for the command and flag mapping.
