package protocol

// Version is the wire protocol this build speaks. The Unix socket's
// first frame in each direction carries it (transport.Handshake), and the
// WebSocket upgrade selects wideboi.v<Version>, so a
// client and server built from different wire formats refuse each
// other with a clear message instead of a decode error (#174).
//
// Bump it for any change an older peer would misread or reject: a new
// or renumbered message, a field whose meaning moved, a codec change.
// Sessions routinely outlive a rebuild, so this is the normal case, not
// an edge. There is no negotiation: peers either match or refuse.
//
// 1 is the first version with a handshake. Everything before it --
// gob, then protobuf without a hello -- shows up as version 0.
// 2 adds whole-pane shift semantics to MsgPanePatch. A version 1 client
// would ignore shift_rows and silently display stale retained rows.
// 3 adds scroll_offset, scrollback_len, and unread_output to MsgPaneUpdate
// and MsgPanePatch for independent per-client scrollback.
// 4 adds MsgPaneMetadata carrying CWD and OSC 1337 user variables.
// 5 adds MsgTrafficRequest/MsgTrafficStats (#179).
// 6 adds VerbToggleStatus and MsgFocusPane (#196).
// 7 adds VerbClaimSize to VerbType for multi-client sizing control (#184).
// 8 adds agent-friendly pane control requests and responses (split, send, capture, close) (#198).
// 9 adds client-requested plain-text history snapshots and absolute
// per-client scroll requests for local search (#183).
// 10 adds split keep, pane exit metadata, and wait requests/responses (#227).
// 11 adds per-pane widths to size claims and exact owner width changes (#70).
// 12 adds input macro snapshots and save requests (#237).
// 13 adds the session's startup directory to layout snapshots (#123).
// 14 adds web server start, stop, and status control requests/responses (#247).
// 15 adds web server enable_tls option and unencrypted exposure warning (#261, #263).
// 16 adds MsgConfigSnapshot for shipping server key bindings and width presets (#270).
// 17 adds the attached client count to layout snapshots, for `wideboi ls`.
// 18 adds paste boolean flag to MsgInput (#312).
// 19 adds link_id to CellData and links table to MsgPaneUpdate/MsgPanePatch for OSC 8 hyperlinks (#328).
// 20 adds wrapped flag to LineData and PaneRow for soft-wrap copy preservation (#337).
// 21 adds MsgPaneNotification for background desktop notifications (#330).
// 22 adds MsgRenamePaneRequest and MsgRenamePaneResponse for user-defined pane renaming (#336).
// 23 adds MsgDumpPaneRequest and MsgDumpPaneResponse for pane screen/scrollback inspection (#327).
// 24 adds MsgPipePaneRequest and MsgPipePaneResponse for raw PTY stream tapping (#333).
// 25 adds pinned boolean flag to ColumnData and VerbTogglePin (#373).
// 26 adds StatusInterrupted to PaneStatus (#383).
// 27 adds MsgSetPaneStatusRequest and MsgSetPaneStatusResponse (#382).
// 28 adds wait-output and wait-status requests and responses (#377).
// 29 adds collapsed column flag and collapse verbs (#386).
// 30 adds MsgPaneClipboard and MsgShowClipboardRequest/Response for pane OSC 52 passthrough.
// 31 adds PaneActivity to layout snapshots for OSC 7501 detail (#426).
// 33 adds MsgSubscribe and MsgEvent for the external event stream (#407).
// 34 adds screen hashes to status and dump-pane, plus expect_screen_hash,
// changed, and tail on send, for verified answers (#419).
// 35 adds MsgMovePaneRequest/Response for moving a live pane between
// sessions (#257).
// 36 adds MsgFollow, MsgFollowState, MsgFollowInfo and MsgFollowReport
// for optional follow/mirror mode between clients (#329).
const Version uint32 = 36
