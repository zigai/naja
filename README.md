# naja

A Go companion library for Cobra CLIs. It handles help layout, flag and argument validation, signal-aware execution, console tables, `doctor` diagnostics, and structured logs while keeping Cobra itself unchanged.

[![go](https://img.shields.io/github/go-mod/go-version/zigai/naja?label=&logo=go&logoColor=white&labelColor=30363d)](go.mod)
[![reference](https://img.shields.io/badge/reference-007d9c?logo=go&logoColor=white&labelColor=30363d)](https://pkg.go.dev/github.com/zigai/naja)
[![license](https://img.shields.io/github/license/zigai/naja?label=license&labelColor=30363d)](LICENSE)

- **Consistent help and errors.** Grouped flags, unified gutters, `[env: ...]` and `[default: ...]` annotations, and POSIX exit codes (`0`, `1`, `2`, and signals).
- **Tables that fit the terminal.** Thin-rule output with ANSI and Unicode width alignment, summary rows, wrapping, and narrow-width shrinking.
- **Ready-made `doctor` and `logs`.** Check runners with repair hooks, rotating JSONL writers, and log filtering over local files or `journalctl`.
- **Contract tests.** Verify help, version, completion, and exit-code behavior in-process with `clitest`.

## Installation

```sh
go get github.com/zigai/naja
```

Requires Go 1.27 or newer.

## Packages

| Package                          | Role                                                                                                                   |
| -------------------------------- | ---------------------------------------------------------------------------------------------------------------------- |
| `github.com/zigai/naja`          | Cobra setup, help rendering, flag and argument validators, execution, and `doctor` command builder                     |
| `github.com/zigai/naja/term`     | Terminal detection, sizing, JSON/JSONL output, paging, editors, prompts, spinners, process groups, and version info    |
| `github.com/zigai/naja/table`    | Thin-rule console tables backed by `go-pretty/v6/table`, with sanitization, shrinking, card fallback, and summary rows |
| `github.com/zigai/naja/doctor`   | Diagnostic reports, check runner, built-in checks, repair execution, and text/JSON renderers                           |
| `github.com/zigai/naja/xdg`      | Read-only XDG Base Directory resolver that ignores relative `XDG_*` values                                             |
| `github.com/zigai/naja/logview`  | Log parser, filters, 16-color/JSONL renderer, rotation-aware file tailer, safe clearing, and `journalctl` reader       |
| `github.com/zigai/naja/logwrite` | Advisory-locked rotating JSONL writer, crash output capture, and log-level resolution                                  |
| `github.com/zigai/naja/logs`     | Standard Cobra `logs`, `logs path`, and optional `logs clear` subcommands                                              |
| `github.com/zigai/naja/clitest`  | In-process CLI runner and contract checker for Cobra command trees                                                     |
| `github.com/zigai/naja/strata`   | Separate Go module bridging `github.com/zigai/strata` config bindings with `naja` tables, editing, and doctor checks   |

## License

[MIT](LICENSE)
