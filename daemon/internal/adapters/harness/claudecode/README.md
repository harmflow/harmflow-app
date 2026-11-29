# Claude Code adapter

## Overview

This package adapts the installed Claude Code CLI to the harness port.

## Interface

- `Adapter` implements detection, profile validation, item lookup, invocation preparation, stream parsing, quota reading, and sign-in support. `[claudecode.go:Adapter]` `[claudecode.go:Detect]` `[claudecode.go:Prepare]` `[claudecode.go:UseToken]` `[quota.go:ReadQuota]` `[signin.go:SignIn]`
- The adapter publishes its harness identifier, display name, supported-version floor, and required CLI flags. `[claudecode.go:ID]` `[claudecode.go:Name]` `[claudecode.go:MinVersion]` `[claudecode.go:requiredFlags]`

## Invariants

- Detection verifies a discovered CLI's identity, version, required flags, capabilities, and sign-in state before declaring readiness. `[claudecode.go:Detect]`
- `Prepare` delivers built-in skills as an execution-scoped plugin and translates permissions into CLI controls. `[claudecode.go:Prepare]`
- Claude Code's sandbox is an opt-in: `Prepare` turns it on around the shell of a `workspace_write` task restricted to its workspace only when the request asks for it — the user's experimental setting, off by default — and the CLI is at least `SandboxMinVersion`. Off, the session starts with no sandbox settings and reads no GitHub token, and the shell's restrictions are reported as not enforced. Why: inside the sandbox, the variable that carries git's authorization header reaches the shell with no value, so every git command fails and a GitHub task cannot reach its repositories. The masked git credential, the fix of that header's denial, and passing the user's git identity to a sandboxed session wait for a later sandbox spike; the sandbox code stays in place as a partial implementation. `[claudecode.go:Prepare]` `[claudecode.go:sandboxed]` `[claudecode.go:sandboxSettings]` `[claudecode.go:withGitHubToken]`
- A saved token is applied through the adapter's token environment variable rather than exposed by inventory values. `[claudecode.go:UseToken]` `[claudecode.go:withToken]`

## Side Effects

- Detection and prepared invocations run the Claude CLI; preparation can create plugin files under an execution directory. `[claudecode.go:Detect]` `[claudecode.go:Prepare]`

## Verification

- Run: `go -C daemon test ./...`
