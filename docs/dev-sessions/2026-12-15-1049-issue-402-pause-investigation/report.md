# #402 phase 1: sustained-output pauses

**Status:** no extended pause reproduced; allocation hotspots confirmed and filed as follow-ups.

Measured 2026-12-15 on darwin/arm64 (Apple M5 Max), Go 1.27.5, at the branch
from `origin/main` (`13288c8`). All numbers come from the commands in
[Reproduction](#reproduction); none come from a live interactive session.

## What was driven

A new harness, `TestSustainedOutputFrameGaps` in
`cmd/wideboi/pause_harness_test.go`, runs the same per-frame path a session
does, in process:

1. write a line into a real 160×48 `term.VT` (the screen starts full of text,
   so every frame renders a full grid);
2. `Pane.UpdateMessageForOffset` (the full render the server performs before
   it ever decides a patch will do);
3. `protocol.BuildPanePatch` when the patch covers fewer than half the rows;
4. `protocol.MarshalServer` and `UnmarshalServer` (the wire cost);
5. `Client.HandleServerMsg` (mirror apply) and `Client.Draw` into an
   offscreen host screen.

Frames are paced at the server's 33 ms interval. Run: 600 frames single-pane,
then 600 frames with three panes on the strip.

## Result

| Case | Frames | Elapsed | Slowest frame | Frames > 100 ms |
|---|---:|---:|---:|---:|
| 1 pane, 160×48 | 600 | 20.2 s | 11.3 ms | 0 |
| 3 panes, 160×48 | 600 | 20.2 s | 15.9 ms | 0 |

Garbage collection during the same 40.5 s run, from `GODEBUG=gctrace=1`
(431 collections):

| Metric | Value |
|---|---:|
| Max stop-the-world (first + third clock field) | 1.225 ms |
| Max full collection cycle | 8.69 ms |
| Heap at the largest cycle | 34 → 35 → 18 MB, 35 MB goal |
| Collection rate | ~10.6 / s |

No frame exceeded 100 ms, so **no extended pause was reproduced**. The
slowest frame (15.9 ms) is under one frame interval and is consistent with
the largest observed GC cycle rather than a stall. This does not disprove the
reported live pauses; it shows this synthetic path did not produce one.

Mutex contention over the whole run: 15.8 ms total delay, 97.7 % of it in
`runtime.unlock`. Lock waits are not a plausible cause in this path.

## Profiles and top sites

Allocation, `-alloc_space` over the run: 11.5 GB total, 284 MB/s combined
server + client.

| Site | Alloc | Share |
|---|---:|---:|
| `ultraviolet.(*Cell).Clone` | 2.64 GB | 22.9 % |
| `ultraviolet.NewBuffer` | 2.01 GB | 17.5 % |
| `protocol.encodeLine` | 1.54 GB | 13.4 % |
| `reflect.unsafe_New` (protobuf) | 1.42 GB | 12.3 % |
| `ultraviolet.NewCell` | 1.42 GB | 12.3 % |
| `protocol.decodeLine` | 0.91 GB | 7.9 % |
| `server.(*Pane).UpdateMessageForOffset` (cumulative) | 4.87 GB | 42.3 % |
| `protocol.MarshalServer` (cumulative) | 1.68 GB | 14.6 % |

CPU top sites are allocation and copying work: `runtime.memclrNoHeapPointers`,
`ultraviolet.Line.Set`, `ultraviolet.(*Cell).Equal`, `runtime.scanObject`,
protobuf unmarshal/append, `runtime.memequal`.

Two added benchmarks isolate the per-frame cost:

| Benchmark | ns/op | B/op | allocs/op |
|---|---:|---:|---:|
| `BenchmarkPaneUpdateStream` (server render + patch + encode, 160×48) | 770,827 | 2,902,001 | 15,737 |
| `BenchmarkClientMultiPaneStream` (3 panes, apply + draw) | 1,350,102 | 2,725,369 | 25,449 |

At 30 frames/s that extrapolates to ~87 MB/s server-side and ~82 MB/s
client-side for this content — consistent with the harness total, and the
reason GC runs ~10 times a second. The allocation rate is the confirmed cost;
the GC pauses it produces stay under ~1.3 ms.

## Attribution

- **Confirmed:** per-frame allocation volume, dominated by full-grid render
  copies on the server and cell cloning in the client mirror.
- **Not confirmed:** any extended (> 100 ms) pause, from GC or locks, in this
  synthetic path.
- **Still open:** whether the reported live pauses come from something this
  harness does not model — real PTY read/write syscalls, socket transport,
  terminal emulator diffing in a real host screen, or an OS-level hiccup
  under long uptime. Correlating a live pause with profiles remains necessary;
  the harness gives a controlled baseline to compare against.

## Follow-ups

Filed as separate issues from this report:

- server-side full-grid render allocation per frame (#439)
- client mirror cell cloning per patch (#440)

## Reproduction

```sh
make web-build
env -u NO_COLOR TERM=xterm-256color \
  WIDEBOI_PAUSE_FRAMES=600 WIDEBOI_PAUSE_PANES=3 \
  WIDEBOI_CPUPROFILE=/tmp/wb402 WIDEBOI_MEMPROFILE=/tmp/wb402 \
  WIDEBOI_MUTEXPROFILE=1 GODEBUG=gctrace=1 \
  go test ./cmd/wideboi -run TestSustainedOutputFrameGaps -count=1 -v

go tool pprof -top -nodecount=15 /tmp/wb402.harness.cpu.<pid>.pprof
go tool pprof -top -nodecount=12 -alloc_space /tmp/wb402.harness.mem.<pid>.pprof
go tool pprof -top 1.harness.mutex.<pid>.pprof   # written in the test's cwd

env -u NO_COLOR TERM=xterm-256color go test ./internal/server ./internal/client \
  -run '^$' -bench 'Benchmark(PaneUpdateStream|ClientMultiPaneStream)$' \
  -benchmem -benchtime=1s -count=1
```
