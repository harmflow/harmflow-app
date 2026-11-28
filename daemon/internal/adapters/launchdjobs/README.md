# launchd jobs adapter

## Overview

This package reads, read-only, the launchd jobs defined on this Mac, for the system schedules screen. It is apart from
the launchd adapter, which writes the daemon's own user agent, and uses nothing of it.

## Interface

- `Reader` is constructed with `New` and implements the system-job-reader port. `[launchdjobs.go:Reader]` `[launchdjobs.go:New]` `[launchdjobs.go:ReadJobs]`
- `Location` names a folder of job definitions, the scope of its jobs, whether the operating system ships them, and the launchd domain they load in. `[launchdjobs.go:Location]`

## Invariants

- The definitions are read from `~/Library/LaunchAgents`, `/Library/LaunchAgents`, `/Library/LaunchDaemons`, `/System/Library/LaunchAgents`, and `/System/Library/LaunchDaemons`; a folder that does not exist is skipped. `[launchdjobs.go:New]` `[launchdjobs.go:ReadJobs]`
- A folder or definition that cannot be read or decoded is reported with its path and reason, and every other definition is still read. `[launchdjobs.go:ReadJobs]` `[launchdjobs.go:readJob]`
- Property lists in XML and binary format are decoded in-package; every offset and length of a binary one is checked, and nesting is bounded. `[plist.go:decodePlist]` `[plist.go:decodeBinary]`
- A job's program and arguments are redacted as an execution's raw output is, and of its environment only the names are kept. `[launchdjobs.go:jobOf]`
- The only command run is `launchctl print <domain>`, once per domain and on macOS alone, for the overrides and the last exit statuses. `[launchdjobs.go:printCommand]` `[launchdjobs.go:parsePrint]`

## Side Effects

- The adapter reads files and runs `launchctl print`; it writes nothing, changes no launchd state, starts no job, and asks for no elevation. `[launchdjobs.go:ReadJobs]` `[launchdjobs.go:printCommand]`

## Verification

- Run: `go -C daemon test ./internal/adapters/launchdjobs/`
