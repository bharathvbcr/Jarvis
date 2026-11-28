# Logs

`jarvis serve` runs under a host (the Rust workbench or an agent's stdio
client) that usually discards its stderr. It therefore keeps a durable,
redacted log. Every other command runs in a terminal and writes there as
before; only `serve` writes this log, and only `serve` prunes it.

The log never touches stdout: stdout stays the serve protocol, one response
per line.

## Where

| OS | Directory |
|---|---|
| macOS | `~/Library/Logs/Jarvis` |
| Windows | `%LOCALAPPDATA%\Jarvis\logs` |
| Linux and others | `$XDG_STATE_HOME/jarvis/logs`, else `~/.local/state/jarvis/logs` |

The live file is `jarvis.log`. It rotates to `jarvis.<YYYY-MM-DD>T<HHMMSS>Z.log`
when it would pass 2 MiB or when the UTC day changes.

## Format

One line per record: `<RFC3339 UTC> <LEVEL> [<target>] <message> key=value...`.
A session starts with `--- jarvis serve start pid N at <time> (v<version>, <os> <arch>) ---`
and ends with `--- jarvis serve end pid N at <time> (outcome ok) ---`; the
outcome is `exit N` when serve failed, including a bad flag, root or broker
found before the host started. Secrets and credentials are redacted before a
line is written. What serve writes to stderr is kept in the log as `WARN
[stderr]` lines and still goes to stderr, including the engine log that
`gussetcheck.DrainLogs` writes on exit. Go runtime crashes and native code that
write straight to file descriptor 2 are not captured. A start marker with no
end marker means the process was killed or crashed: only a normal return, an
error and a Go panic write the end marker. A bad flag copies the whole usage
text into the log as `WARN [stderr]` lines.

## Retention

7 days and 64 MiB per directory. Each `serve` start removes archives older
than 7 days, then the oldest archives until the directory fits. Only files
named `jarvis.*.log` are touched. A full write queue drops records and counts
them; the count is written as a summary line.

## Settings

| Variable | Effect |
|---|---|
| `JARVIS_LOG_DIR` | Absolute directory to use instead of the default. A relative path is refused, so a log cannot land in a repository. |
| `JARVIS_FILE_LOG` | `0`, `false`, `off` or `no` turns the log off. |
| `JARVIS_LOG_LEVEL` | `debug`, `info` (default), `warn` or `error`. |

Under `go test` the log is off unless `JARVIS_LOG_DIR` is set.

## `jarvis logs`

```sh
jarvis logs                  # directory, retention, the files
jarvis logs --path           # only the directory
jarvis logs --tail 50        # last 50 lines, newest archive plus live file
jarvis logs --json --tail 50 # one JSON object: dir, enabled, retention, files, tail
```

The `jarvis doctor` command (not the `jarvis.doctor` operation, whose result is unchanged) also reports a `log` object (`dir`, `enabled`, `retention_days`,
`max_dir_bytes`). `jarvis logs` only reads; it never prunes.

## Handing logs to an issue or an agent

Run `jarvis logs --json --tail 200` and attach the output, or attach the
newest `jarvis.log`. Lines are redacted, but read them before posting. An
agent can run the same command, or read the directory named by
`jarvis logs --path`.

## Other logs

- `.local/inputs/serve.log` inside a project is a separate audit trail of
  inputs operations (`jarvis.inputs.*`: operation, actor, application, key,
  values redacted). It is project-local, rotated by deleting it past 1 MiB, and
  not affected by this log.
- Manvi, DevCouncil and Waylode each keep their own logs, in
  `~/Library/Logs/Manvi`, `~/Library/Logs/DevCouncil` and
  `~/Library/Logs/Waylode` on macOS. Jarvis does not read or prune them; see each
  product's own documentation.
