# #402 phase 1: sustained-output pauses

**Status:** no extended pause reproduced; allocation hotspots confirmed and filed as follow-ups (#439, #440).

Measured 2026-12-15 on darwin/arm64 (Apple M5 Max), Go 1.27.5, from
`origin/main` at `13288c8`. All numbers come from the commands in
[Reproduction](#reproduction); none come from a live interactive session.

## What was driven

`TestSustainedOutputFrameGaps` in `cmd/wideboi/pause_harness_test.go` runs the
same per-frame path a session does, in process:

1. write a line into a real 160×48 `term.VT` (the screen starts full of text,
   so every frame renders a full grid);
2. `Pane.UpdateMessageForOffset` — the full render the server performs before
   it ever decides a patch will do;
3. stamp the wire generation (the broadcaster does this in a live server; the
   renderer does not) and `protocol.BuildPanePatch` when a patch covers less
   than half the rows;
4. `protocol.MarshalServer` and `UnmarshalServer` — the wire cost;
5. `Client.HandleServerMsg` (mirror apply) and `Client.Draw` into an offscreen
   host screen.

Frames are paced at the server's 33 ms interval. Run: 600 frames single-pane,
then 600 frames with three panes on the strip.

## Result

| Case | Frames | Elapsed | Slowest frame | Frames > 100 ms |
|---|---:|---:|---:|---:|
| 1 pane, 160×48 | 600 | 20.2 s | 11.5 ms | 0 |
| 3 panes, 160×48 | 600 | 20.2 s | 18.9 ms | 0 |

Garbage collection over the same 40.5 s, from `GODEBUG=gctrace=1`
(287 collections):

| Metric | Value |
|---|---:|
| Max stop-the-world (first + third clock field) | 5.82 ms |
| Max full collection cycle | 12.10 ms |
| Heap at the largest cycle | 85 → 86 → 42 MB, 87 MB goal |
| Collection rate | ~7.1 / s |

No frame exceeded 100 ms, so **no extended pause was reproduced**. The slowest
frame (18.9 ms) is inside one frame interval and consistent with the largest
observed GC cycle. This does not disprove the reported live pauses; it shows
this synthetic path did not produce one.

Mutex contention over the whole run: 12.5 ms total delay, 92 % of it in
`runtime.unlock`. Lock waits are not a plausible cause in this path.

## Profiles and top sites

Allocation, `-alloc_space` over the run: 7.11 GB total, ~176 MB/s combined
server + client.

| Site | Alloc | Share |
|---|---:|---:|
| `ultraviolet.(*Cell).Clone` | 2.61 GB | 36.6 % |
| `ultraviolet.NewBuffer` | 1.98 GB | 27.8 % |
| `ultraviolet.NewCell` | 1.41 GB | 19.8 % |
| `server.(*Pane).UpdateMessageForOffset` (cumulative) | 4.76 GB | 66.9 % |
| `client.(*Client).applyPaneUpdateLocked` (cumulative) | 1.96 GB | 27.7 % |
| `protocol.encodeLine` (patch rows only) | 65 MB | 0.9 % |
| `protocol.MarshalServer` (cumulative) | 71 MB | 1.0 % |

Attribution of the two dominant blocks:

- **Server render, 4.76 GB (66.9 %)** — `UpdateMessageForOffset` draws the
  whole grid through `vt.Emulator.Draw` into a fresh buffer every frame:
  `Cell.Clone` 1.95 GB, `NewBuffer` 1.98 GB, `NewCell` 1.41 GB. This is the
  full-grid render the server does even when a one-row patch is what goes on
  the wire (#439).
- **Client mirror, 1.96 GB (27.7 %)** — `applyPaneUpdateLocked` rebuilds the
  mirror on every accepted message: `Cell.Clone` and `NewCell` again. Client
  `Draw` itself is only 119 MB (#440).

CPU top sites are allocation and copying work: `runtime.memclrNoHeapPointers`,
`ultraviolet.Line.Set`, `ultraviolet.colorEqual`, `runtime.scanObject`,
protobuf unmarshal/append, `runtime.memequal`.

Two added benchmarks isolate the per-frame cost:

| Benchmark | ns/op | B/op | allocs/op |
|---|---:|---:|---:|
| `BenchmarkPaneUpdateStream` (server render + patch + encode, 160×48) | 479,666 | 2,194,618 | 8,290 |
| `BenchmarkClientMultiPaneStream` (3 panes, apply + draw) | 1,358,192 | 2,725,315 | 25,449 |

Note the stream benchmark writes a new line at the bottom each frame, which
scrolls the whole screen, so most frames still carry a shift patch rather than
a one-row patch. That is the realistic sustained-output case, and it shows the
wire is cheap (encode 0.9 %) while rendering dominates.

## Attribution

- **Confirmed:** per-frame allocation volume, dominated by full-grid rendering
  in `UpdateMessageForOffset` (two thirds) and the client mirror rewrite (one
  quarter). Wire encoding is under 1 % once patches are actually used.
- **Not confirmed:** any extended (> 100 ms) pause, from GC or locks, in this
  synthetic path.
- **Still open:** whether the reported live pauses come from something this
  harness does not model — real PTY read/write syscalls, socket transport,
  terminal emulator diffing against a real host screen, or an OS-level hiccup
  under long uptime. Correlating a live pause with profiles remains necessary;
  the harness gives a controlled baseline to compare against.

## Follow-ups

- #439 server render: stop drawing the full grid per frame.
- #440 client mirror: stop cloning the whole mirror per accepted message.

## A harness detail worth keeping

`UpdateMessageForOffset` does not stamp `MsgPaneUpdate.Generation`; the
server's broadcaster does (`internal/server/paneupdates.go`). A harness or
benchmark that forgets this makes `BuildPanePatch` refuse every frame, and then
it measures full-update serialization while claiming to measure patches. Both
the harness and the benchmark stamp the generation explicitly, with a comment.

## Reproduction

```sh
make web-build
env -u NO_COLOR TERM=xterm-256color \
  WIDEBOI_PAUSE_FRAMES=600 WIDEBOI_PAUSE_PANES=3 \
  WIDEBOI_CPUPROFILE=/tmp/wb402 WIDEBOI_MEMPROFILE=/tmp/wb402 \
  WIDEBOI_MUTEXPROFILE=/tmp/wb402 GODEBUG=gctrace=1 \
  go test ./cmd/wideboi -run TestSustainedOutputFrameGaps -count=1 -v

go tool pprof -top -nodecount=15 /tmp/wb402.harness.cpu.<pid>.pprof
go tool pprof -top -nodecount=12 -alloc_space /tmp/wb402.harness.mem.<pid>.pprof
go tool pprof -top -nodecount=10 /tmp/wb402.harness.mutex.<pid>.pprof

env -u NO_COLOR TERM=xterm-256color go test ./internal/server ./internal/client \
  -run '^$' -bench 'Benchmark(PaneUpdateStream|ClientMultiPaneStream)$' \
  -benchmem -benchtime=1s -count=1
```

The harness writes profiles with the product's own file naming
(`profilePath` in `cmd/wideboi/profile.go`); `WIDEBOI_MUTEXPROFILE` is a
harness-only prefix and sets the mutex sampling fraction to 1.
