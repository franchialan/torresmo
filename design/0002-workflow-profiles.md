# Design 0002: Workflow profiles and secrets for `workflow run`

| | |
|---|---|
| Status | **Proposed** |
| Target | v0.10 |
| Scope | CLI (`workflow`), `internal/workflow`, new `internal/secrets`, storage, docs |

## 1. Context

`torresmo workflow run` wraps [act](https://github.com/nektos/act). Real use
(running a GitHub Enterprise composite action from a local checkout against a
caller repository, because Actions is disabled on that GHES) showed what is
missing today:

| Need | Today |
|---|---|
| Repeat the same run (workflow, job, event, inputs) | Retype the flags; `workflow_dispatch` inputs only through act's `.input` file in the repository |
| Keep secrets out of plain files | Only `--secret KEY=VALUE` or act's `.secrets` file in the repository |
| Keep secrets out of process arguments | `--secret KEY=VALUE` is on `torresmo`'s command line, and Torresmo forwards it to act as `-s KEY=VALUE`: the value is visible in `ps` for the whole run |
| GHES instance, act's `--local-repository`, `--artifact-server-path` | Not exposed. act ≥ 0.2.99 **ignores them in a project `.actrc`** (they reach host resources); the workaround is `XDG_CONFIG_HOME=<dir>` pointing at a private act config |
| Custom runner images (`-P self-hosted=…`) | Only through `.actrc`; once any `.actrc` exists Torresmo stops adding its default images |
| Values typed by hand that must not be stored | Nothing: output is kept (last 10 KB) in `~/.torresmo/torresmo.db`; act masks secrets, but nothing else is redacted |

The workaround in use is a ~200-line wrapper script (Keychain lookups, a
temporary `.secrets`, a private act config, scenario files). This design moves
that into Torresmo so it works for any project.

## 2. Goals

1. A **profile** names a complete run: workflow, job, event, inputs, env,
   vars, act settings, cluster. `torresmo workflow run --profile <name>`.
2. Secrets in a profile are **references**, resolved at run time from a
   provider (OS keychain, environment, command, file, prompt). Profiles never
   contain secret values.
3. Secret values never appear in process arguments, in the repository, in
   Torresmo's output or in the run history. They exist on disk only in a
   `0600` temporary file outside the repository, for the duration of the run.
4. act settings that act refuses from a project `.actrc` (GHES instance, local
   repositories, artifact server path) can be set by the user, passed as
   command-line flags to act, without editing `~/.actrc` or using
   `XDG_CONFIG_HOME`.
5. Profiles can be shared in the repository **without** giving a cloned
   repository the power to read the user's keychain, run commands or mount host
   paths before the user has reviewed it.
6. `workflow run` without `--profile` keeps working as today (plus two safe
   improvements, 4.8).

## 3. Non-goals

- A general secret manager. Torresmo stores secrets only through the OS
  keychain (`workflow secret set`) and never in its own database.
- Native providers for specific vaults (HashiCorp Vault, 1Password, AWS).
  The `command` provider covers them (`vault kv get -field=…`, `op read …`).
- Templating in profiles (`{{ }}`). Values are literal; CLI overrides cover
  per-run values.
- Running profiles through the act-in-Docker fallback (4.9).
- Windows keychain (Credential Manager). Linux and macOS only in v0.10.

## 4. Design

### 4.1 Where profiles live

| File | Trust | Typical content |
|---|---|---|
| `.torresmo/workflows.yaml` at the repository root (found by walking up from the working directory to the directory that contains `.git`) | **Untrusted** until the user runs `torresmo workflow profile trust` (4.6) | Shared profiles: workflow, job, event, inputs, secret references |
| `~/.torresmo/workflows.yaml` | Trusted (the user's own file) | Personal profiles, or personal additions to a project profile |

Profiles are merged by name: a user profile with the same name **extends** the
project profile (maps merge key by key, user wins; scalars and lists are
replaced). A user profile may also `extends: <project-profile>` under a
different name.

### 4.2 File format

```yaml
apiVersion: torresmo.io/v1
kind: WorkflowProfiles
profiles:
  sdp-int-deploy:
    description: Deploy a version to the int ring through the SDP action
    workflow: sdp-local-test.yml          # file in .github/workflows (or a path, see below)
    job: sdp-deploy
    event: workflow_dispatch
    inputs:
      target_rings: '["int"]'
      bake_time_in_minutes: "0"
      auto_promote: "true"
    requiredInputs: [artifact_version]    # must come from --input
    env: {}                               # act --env-file (not secret, not masked)
    vars: {}                              # act --var-file (`vars.*` context)
    secrets:
      GITHUB_TOKEN: {command: [gh, auth, token, -h, github.tools.sap]}
      GH_TOKEN:     {command: [gh, auth, token, -h, github.tools.sap]}
      IAS_TECH_USERNAME: {keychain: northstar/IAS_TECH_USERNAME}
      IAS_TECH_PASSWORD: {keychain: northstar/IAS_TECH_PASSWORD}
      PIPER_VAULTAPPROLEID: {keychain: northstar/PIPER_VAULTAPPROLEID, optional: true}
    act:
      githubInstance: github.tools.sap
      containerArchitecture: linux/amd64
      platforms:
        self-hosted: sdp-act-runner:24.04
        solinas: sdp-act-runner:24.04
      pull: false
      localRepositories:
        concur-sap-ecosystem/northstar-pipeline-github@feat/x: ../northstar-pipeline-github
      artifactServerPath: ./act-artifacts
      extraArgs: []                       # escape hatch, passed verbatim (after validation, 4.5)
    cluster: ""                           # same as --cluster
```

Rules:

- `workflow` is a file name in `.github/workflows/` or a path relative to the
  repository root (GitHub only runs root workflows, so local-only workflows can
  live elsewhere, e.g. `test/workflows/sdp-local.yml`). Torresmo passes it as
  `-W <path>` and rejects paths outside the repository.
- Relative paths (`localRepositories`, `artifactServerPath`, `file` secrets) are
  resolved against the directory of the file that declares them, then made
  absolute before act sees them.
- Keys of `inputs`, `env`, `vars`, `secrets` must match `^[A-Za-z_][A-Za-z0-9_]*$`.
- Unknown fields are rejected (`yaml.v3` `KnownFields(true)`), so typos fail
  instead of being ignored.
- `requiredInputs` without a value at run time → error before act starts.

### 4.3 Secret providers

A secret reference is a map with exactly one provider key, plus `optional`.

| Provider | Example | Resolution |
|---|---|---|
| `keychain` | `{keychain: northstar/IAS_TECH_PASSWORD}` | OS keychain item, service `torresmo`, account `<value>`. macOS: `security find-generic-password -s torresmo -a <account> -w`. Linux: `secret-tool lookup service torresmo account <account>`. Written with `torresmo workflow secret set` (4.7) |
| `env` | `{env: IAS_TECH_PASSWORD}` | Environment variable of the `torresmo` process |
| `command` | `{command: [gh, auth, token]}` | Runs the argv (no shell), stdout without the trailing newline. Timeout 30 s, stderr shown on failure, stdout never shown |
| `file` | `{file: ~/.config/foo/token}` | Whole file without the trailing newline. Refused if group- or world-readable (mode & 0077 ≠ 0) |
| `prompt` | `{prompt: "IAS password"}` | Asks with hidden input (`golang.org/x/term`). Fails when stdin is not a terminal |

- Resolution happens **before** act starts, in a fixed order (sorted keys), so
  a failure stops the run with nothing started and nothing written.
- A missing value (item not found, empty output, unset variable) is an error
  naming the secret and the provider, never the value. `optional: true` turns
  it into a warning and the secret is left out.
- Values are kept in memory only for the run, and the temporary file is removed
  as soon as act exits (4.4).

### 4.4 How values reach act

For a run, Torresmo creates `os.MkdirTemp("", "torresmo-workflow-*")` (mode
`0700`, **outside the repository**) and writes, each with mode `0600`:

| File | act flag | Content |
|---|---|---|
| `secrets` | `--secret-file <path>` | resolved secrets, plus `--secret` values from the CLI |
| `inputs` | `--input-file <path>` | profile `inputs` + `--input` overrides |
| `vars` | `--var-file <path>` | profile `vars` + `--var` overrides |
| `env` | `--env-file <path>` | profile `env` + `--env` overrides |

Values are written in act's dotenv format; values with newlines (PEM keys) are
written in act's multi-line form, and a value that cannot be represented is an
error instead of a silent truncation.

The directory is removed with `defer` and on `SIGINT`/`SIGTERM` (the existing
`signal.NotifyContext` cancels act, then cleanup runs). A crash can leave the
directory in the OS temp dir; `torresmo cleanup` removes stale
`torresmo-workflow-*` directories older than 24 h.

Precedence, lowest to highest: workflow defaults → project profile → user
profile → CLI flags (`--input`, `--var`, `--env`, `--secret`).

Passing explicit files also stops act from reading the repository's `.secrets`,
`.input`, `.vars`, `.env`, so a stale file there cannot override the profile.

### 4.5 act settings

Torresmo builds act's command line from the profile:

| Profile field | act flag |
|---|---|
| `act.githubInstance` | `--github-instance` |
| `act.containerArchitecture` | `--container-architecture` |
| `act.platforms` | `-P label=image` (sorted). When set, Torresmo does not add its default images |
| `act.pull` | `--pull=<bool>` |
| `act.localRepositories` | `--local-repository repo@ref=<abs path>` (path must exist) |
| `act.artifactServerPath` | `--artifact-server-path <abs path>` (created if missing) |
| `act.extraArgs` | appended verbatim; rejected if they set a flag Torresmo already manages (`-s`, `--secret-file`, `--input-file`, `--var-file`, `--env-file`, `-W`, `-j`, `--network`) |

Command-line flags are accepted by act regardless of the project `.actrc`
restriction; the trust step (4.6) is what makes it safe to take them from a
project file.

### 4.6 Trust for project profiles

A cloned repository must not be able to read the user's keychain, run a
command, mount a host directory into containers or redirect tokens to another
GitHub instance just because the user ran `torresmo workflow run --profile x`.

- `~/.torresmo/trusted-workflows.json` maps the absolute path of each trusted
  `.torresmo/workflows.yaml` to the sha256 of its content and the time it was
  trusted. Written with mode `0600`.
- Using a profile that comes (fully or partly) from an untrusted or changed
  project file fails before anything is resolved:

  ```
  Error: .torresmo/workflows.yaml is not trusted (new or changed since you trusted it).
  Review it, then run: torresmo workflow profile trust
  ```

- `torresmo workflow profile trust` prints what the file will be allowed to do
  and asks for confirmation (or `--yes`):

  ```
  Profiles in /path/repo/.torresmo/workflows.yaml (sha256 3f2a…):
    sdp-int-deploy
      reads keychain:   northstar/IAS_TECH_USERNAME, northstar/IAS_TECH_PASSWORD
      runs command:     gh auth token -h github.tools.sap
      GitHub instance:  github.tools.sap
      mounts host path: ../northstar-pipeline-github (local repository)
      writes host path: ./act-artifacts
  Trust this file? [y/N]
  ```

- `torresmo workflow profile untrust [path]` removes the entry.
- Profiles that use **only** `env` and `prompt` secrets and no host-reaching
  act settings still require trust: the rule is per file, simple to explain,
  and a changed file is always reviewed again.
- The user file `~/.torresmo/workflows.yaml` is never checked.

### 4.7 Commands

```
torresmo workflow run [--profile NAME] [--input K=V]... [--var K=V]... [--env K=V]...
                      [--secret KEY | --secret KEY=VALUE]...  (existing flags unchanged)
torresmo workflow profile list                 # name, source (project/user), trusted?
torresmo workflow profile show NAME            # merged profile, secrets as references only
torresmo workflow profile trust [--yes] [path]
torresmo workflow profile untrust [path]
torresmo workflow secret set ACCOUNT           # hidden prompt or stdin; stores in the OS keychain
torresmo workflow secret list                  # accounts under service "torresmo", names only
torresmo workflow secret delete ACCOUNT
```

`workflow run --profile x --dry-run` prints the resolved plan: act command line
with secret values replaced by `***`, the input/var/env keys and the secret
**names** with their provider, and does not resolve `command`/`prompt`
providers.

### 4.8 Changes without `--profile`

1. `--secret KEY` (no `=`) reads the value from the environment of `torresmo`,
   like `act -s KEY`. Today such entries are silently dropped.
2. All `--secret` values go to act through the temporary `--secret-file` (4.4)
   instead of `-s KEY=VALUE`, so they are no longer in act's process
   arguments. `--secret KEY=VALUE` itself stays on torresmo's own command line;
   the help text and docs point to `--secret KEY` and profiles instead.
3. `--input K=V` and `--var K=V` are added (today inputs need a `.input` file).

When the user passes none of these flags and no profile, the act command line
is the same as today (golden test), so act still reads the repository's
`.secrets`/`.input` files as before.

### 4.9 act-in-Docker fallback

When `act` is not installed Torresmo runs act in a container with the
repository mounted read-only. Profiles with secrets, local repositories or an
artifact path would need more mounts and the temporary directory inside that
container. v0.10 refuses `--profile` in this mode with
`profiles need act installed (brew install act)`. Plain runs keep the fallback.

### 4.10 Output and run history

- Before a run's output is stored (`SaveWorkflowRun`, last 10 KB), every
  resolved secret value (and its base64 form) is replaced by `***`. act already
  masks secrets in its own log, but values can also come back in other forms
  (error messages, a step echoing an env var).
- The error message stored with the run goes through the same redaction.
- `WorkflowRunRecord` gets a `Profile` field (new nullable column `profile`;
  existing rows read as empty). The dashboard shows it next to the workflow
  name.

### 4.11 Example: the SDP setup that motivated this design

Repository `nginx-sdp` (caller), file `.torresmo/workflows.yaml` committed by
the team:

```yaml
apiVersion: torresmo.io/v1
kind: WorkflowProfiles
profiles:
  sdp-int:
    workflow: test/workflows/sdp-local.yml
    job: sdp-deploy
    event: workflow_dispatch
    inputs: {target_rings: '["int"]', bake_time_in_minutes: "0", auto_promote: "true"}
    requiredInputs: [artifact_version]
    secrets:
      GITHUB_TOKEN: {command: [gh, auth, token, -h, github.tools.sap]}
      GH_TOKEN:     {command: [gh, auth, token, -h, github.tools.sap]}
      IAS_TECH_USERNAME: {keychain: northstar/IAS_TECH_USERNAME}
      IAS_TECH_PASSWORD: {keychain: northstar/IAS_TECH_PASSWORD}
    act:
      githubInstance: github.tools.sap
      containerArchitecture: linux/amd64
      platforms: {self-hosted: sdp-act-runner:24.04, solinas: sdp-act-runner:24.04}
      pull: false
      artifactServerPath: ./act-artifacts
```

Each developer adds, in `~/.torresmo/workflows.yaml`, the part that depends on
their machine:

```yaml
apiVersion: torresmo.io/v1
kind: WorkflowProfiles
profiles:
  sdp-int:
    act:
      localRepositories:
        concur-sap-ecosystem/northstar-pipeline-github@feat/x: /Users/me/repos/northstar-pipeline-github
```

```bash
torresmo workflow secret set northstar/IAS_TECH_USERNAME
torresmo workflow secret set northstar/IAS_TECH_PASSWORD
torresmo workflow profile trust
torresmo workflow run --profile sdp-int --input artifact_version=1.0.0-20260826221719
```

No `.secrets`, `.input`, `.act-config` or `XDG_CONFIG_HOME`; the wrapper
script becomes unnecessary.

## 5. Behaviour matrix (tests to write first)

### 5.1 Profiles: load, merge, validate (`internal/workflow/profile_test.go`)

| Test | Expected |
|---|---|
| `TestLoad_ProjectOnly_FoundFromSubdirectory` | Walks up to the directory with `.git` |
| `TestLoad_UserExtendsProjectSameName_MapsMergeUserWins` | `inputs`/`secrets`/`act.platforms` merged per key; `job` replaced |
| `TestLoad_ExtendsOtherName` and `TestLoad_ExtendsCycle_Error` | Chain resolved; cycle rejected |
| `TestLoad_UnknownField_Error` | `jbo:` → error with line number |
| `TestLoad_InvalidKeyNames_Error` | `inputs: {"a-b": x}` rejected |
| `TestLoad_WorkflowPathOutsideRepo_Error` | `../../x.yml` rejected |
| `TestLoad_RelativePathsResolvedAgainstDeclaringFile` | Project path vs user path |
| `TestLoad_SecretReferenceWithTwoProviders_Error` / `NoProvider_Error` | Exactly one provider |
| `TestLoad_ExtraArgsManagedFlag_Error` | `extraArgs: ["-s", "X=1"]` rejected |
| `TestLoad_ProfileNotFound_ListsAvailable` | Error lists names |
| `TestLoad_NoFiles_ProfileFlagErrors` | Clear error, no act |

### 5.2 Trust (`profile_trust_test.go`)

| Test | Expected |
|---|---|
| `TestRun_UntrustedProjectFile_FailsBeforeResolving` | No provider called (fake records zero calls), no temp dir created |
| `TestRun_TrustedThenModified_FailsAgain` | Hash mismatch → same error |
| `TestTrust_RecordsHashAndMode0600` | File content and permissions |
| `TestTrust_SummaryListsKeychainCommandsHostPathsInstance` | Golden output |
| `TestUntrust_RemovesEntry` | |
| `TestRun_UserOnlyProfile_NoTrustNeeded` | |
| `TestRun_UserExtendsUntrustedProject_StillFails` | Mixing does not bypass trust |

### 5.3 Secret providers (`internal/secrets/*_test.go`, fake exec and keychain)

| Test | Expected |
|---|---|
| `TestKeychain_macOS_UsesSecurityWithServiceTorresmo` / `TestKeychain_Linux_UsesSecretTool` | Exact argv; value from stdout |
| `TestKeychain_NotFound_ErrorNamesAccountNotValue` | |
| `TestEnv_Unset_Error`; `TestEnv_Optional_WarnsAndOmits` | |
| `TestCommand_NoShell_ExactArgv` | `[gh, auth, token]` executed without `sh -c` |
| `TestCommand_Timeout30s_Error`; `TestCommand_NonZero_ShowsStderrNotStdout` | |
| `TestCommand_EmptyOutput_Error` | |
| `TestFile_GroupReadable_Refused`; `TestFile_TrailingNewlineTrimmed` | |
| `TestPrompt_NoTTY_Error` | |
| `TestResolve_FirstFailureStopsAndNothingWritten` | Temp dir absent |
| `TestResolve_ErrorsNeverContainValues` | Fuzz-style: random values never in any error string |

### 5.4 Delivery to act (`runner_test.go`, fake act binary that records argv and copies the files it receives)

| Test | Expected |
|---|---|
| `TestRun_SecretsNeverInActArgv` | No resolved value and no `--secret` value in argv; `--secret-file` present |
| `TestRun_TempFilesMode0600OutsideRepoAndRemovedAfterSuccess` | Fake act checks mode and location; dir gone after |
| `TestRun_TempFilesRemovedAfterActFailure` and `…AfterCancel` | SIGINT during fake act |
| `TestRun_PrecedenceCLIOverUserOverProject` | For inputs, vars, env, secrets |
| `TestRun_RequiredInputMissing_FailsBeforeAct` | |
| `TestRun_MultilineSecretWrittenInActFormat` | Fake act parses it back identical |
| `TestRun_PlatformsFromProfile_NoDefaultImages` | |
| `TestRun_LocalRepositoryMissingPath_Error` | |
| `TestRun_ProfileWithoutAct_FallbackRefused` | |
| `TestRun_NoProfileNoNewFlags_ArgvUnchangedGolden` | Same argv as v0.9 |
| `TestRun_SecretKeyWithoutValue_ReadsEnv` | Previously dropped |
| `TestRun_DryRun_RedactsAndDoesNotRunCommandOrPrompt` | |

### 5.5 History (`runner_test.go`, `sqlite_test.go`)

| Test | Expected |
|---|---|
| `TestSave_RedactsSecretValuesAndBase64InOutputAndError` | |
| `TestSave_ProfileColumnStored`; `TestList_OldRowsWithoutProfile` | Migration adds nullable column |

### 5.6 Commands (`internal/cli/workflow_profile_test.go`)

| Test | Expected |
|---|---|
| `TestSecretSet_ReadsHiddenPromptOrStdin_NotArgv` | `security add-generic-password … -w` without the value in argv (value through stdin/prompt) |
| `TestSecretList_NamesOnly` | |
| `TestProfileShow_SecretsAsReferencesOnly` | |

### 5.7 End-to-end (`internal/e2e`, real Docker + act, skipped without them)

A workflow that echoes a secret and an input and uploads an artifact, run with
a profile using the `env` and `command` providers: job succeeds, log shows
`***`, the stored run output contains no value, the temp dir is gone, the
artifact exists in `artifactServerPath`.

## 6. Risks

| Risk | Mitigation |
|---|---|
| A trusted file is later edited to exfiltrate a secret | Trust is bound to the content hash; any change requires `trust` again with the summary |
| A workflow prints a secret in a form act does not mask | Redaction before storing (4.10); act's own masking for the live log. Documented: Torresmo cannot stop a workflow from sending a secret it was given |
| Secrets left on disk after a crash | `0600` files in a `0700` temp dir outside the repo; `torresmo cleanup` removes stale dirs |
| act changes flag names or dotenv parsing | Flags are covered by the fake-act golden tests; the e2e test runs the real act version pinned in CI |
| Keychain prompts on first access (macOS "allow" dialog) | Documented; `secret set` stores the item with `security` as the trusted application |
| Linux without Secret Service (`secret-tool` missing) | `keychain` provider fails with a hint to use `env`, `command` or `file` |

## 7. Migration

- No change for existing users: without `--profile` and the new flags, act gets
  the same arguments (golden test).
- Users of `--secret KEY=VALUE` get the same behaviour; the value is now passed
  to act through a file.
- Run history: new nullable `profile` column; old rows show no profile.

## 8. Implementation plan (one PR each)

1. **Delivery:** temp dir + `--secret-file`/`--input-file`/`--var-file`/`--env-file`,
   `--input`, `--var`, `--secret KEY` from env, redaction before storage,
   golden test for the unchanged argv. Fake act test helper.
2. **Profiles (user file only):** format, loader, validation, merge, `--profile`,
   `profile list/show`, act settings (4.5), `--dry-run` plan, fallback refusal.
3. **Providers:** `internal/secrets` (keychain macOS/Linux, env, command, file,
   prompt) and `workflow secret set/list/delete`.
4. **Project profiles and trust:** discovery, `trusted-workflows.json`,
   `profile trust/untrust`, mixing rules, `cleanup` of stale temp dirs.
5. **History and dashboard:** `profile` column, dashboard display.
6. **Docs and example:** `docs/workflows.md` (profiles, secrets, trust,
   GHES), CLI reference, an example profile with a local-only workflow.

## 9. Open questions

1. **Location of the user file:** `~/.torresmo/workflows.yaml` (next to the
   data directory, chosen here) or the OS config directory
   (`os.UserConfigDir()/torresmo/`).
2. **Keychain service name:** one service `torresmo` with namespaced accounts
   (`northstar/IAS_TECH_PASSWORD`, chosen here) or one service per project.
3. **Should `env`-only project profiles skip trust?** Chosen: no (one rule per
   file).
4. **Profiles for `pipeline run` (Torresmofile):** same secret providers could
   apply; out of scope here, but `internal/secrets` is written so it can be
   reused.
