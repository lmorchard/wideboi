package protocol

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/lmorchard/wideboi/internal/protocol/wirepb"
	"google.golang.org/protobuf/proto"
)

// MarshalClient, UnmarshalClient, MarshalServer and UnmarshalServer are the
// only conversion points between the application's messages and the
// generated wire schema. The Go structs stay the in-process model because
// the patch code copies and compares them by value, which generated
// messages do not support. Unknown messages are errors instead of silently
// disappearing from a transport. TestCodecRoundTripsEveryField fails if a
// field added to a message is not converted here.
func MarshalClient(msg any) ([]byte, error) {
	env := &wirepb.ClientMessage{}
	switch m := msg.(type) {
	case MsgAttach:
		env.Msg = &wirepb.ClientMessage_Attach{Attach: &wirepb.MsgAttach{Cols: int32(m.Cols), Rows: int32(m.Rows)}}
	case MsgVerb:
		widths := make(map[int32]int32, len(m.Widths))
		for id, width := range m.Widths {
			widths[int32(id)] = int32(width)
		}
		if m.Widths == nil {
			widths = nil
		}
		env.Msg = &wirepb.ClientMessage_Verb{Verb: &wirepb.MsgVerb{Verb: wirepb.VerbType(m.Verb), PaneId: int32(m.PaneID), Widths: widths}}
	case MsgSetPaneWidth:
		env.Msg = &wirepb.ClientMessage_SetPaneWidth{SetPaneWidth: &wirepb.MsgSetPaneWidth{PaneId: int32(m.PaneID), Width: int32(m.Width)}}
	case MsgMouse:
		env.Msg = &wirepb.ClientMessage_Mouse{Mouse: &wirepb.MsgMouse{PaneId: int32(m.PaneID), Kind: wirepb.MouseKind(m.Kind), X: int32(m.X), Y: int32(m.Y), Button: int32(m.Button), Mod: int32(m.Mod)}}
	case MsgInput:
		env.Msg = &wirepb.ClientMessage_Input{Input: &wirepb.MsgInput{PaneId: int32(m.PaneID), Key: encodeKey(m.Key), Data: m.Data, Paste: m.Paste}}
	case MsgResize:
		env.Msg = &wirepb.ClientMessage_Resize{Resize: &wirepb.MsgResize{Cols: int32(m.Cols), Rows: int32(m.Rows)}}
	case MsgScroll:
		env.Msg = &wirepb.ClientMessage_Scroll{Scroll: &wirepb.MsgScroll{PaneId: int32(m.PaneID), Delta: int32(m.Delta), SetAbsolute: m.SetAbsolute, Offset: int32(m.Offset), AnchorHistory: m.AnchorHistory, HistoryLen: int32(m.HistoryLen)}}
	case MsgHistoryRequest:
		env.Msg = &wirepb.ClientMessage_HistoryRequest{HistoryRequest: &wirepb.MsgHistoryRequest{PaneId: int32(m.PaneID)}}
	case MsgPaneResync:
		env.Msg = &wirepb.ClientMessage_PaneResync{PaneResync: &wirepb.MsgPaneResync{PaneId: int32(m.PaneID)}}
	case MsgDetach:
		env.Msg = &wirepb.ClientMessage_Detach{Detach: &wirepb.MsgDetach{}}
	case MsgShutdown:
		env.Msg = &wirepb.ClientMessage_Shutdown{Shutdown: &wirepb.MsgShutdown{}}
	case MsgStatusRequest:
		env.Msg = &wirepb.ClientMessage_StatusRequest{StatusRequest: &wirepb.MsgStatusRequest{}}
	case MsgTrafficRequest:
		env.Msg = &wirepb.ClientMessage_TrafficRequest{TrafficRequest: &wirepb.MsgTrafficRequest{}}
	case MsgSplitRequest:
		env.Msg = &wirepb.ClientMessage_SplitRequest{SplitRequest: &wirepb.MsgSplitRequest{Command: validUTF8(m.Command), Cwd: validUTF8(m.Cwd), AfterPaneId: int32(m.AfterPaneID), Keep: m.Keep, Label: validUTF8(m.Label)}}
	case MsgSendInputRequest:
		env.Msg = &wirepb.ClientMessage_SendInputRequest{SendInputRequest: &wirepb.MsgSendInputRequest{PaneId: int32(m.PaneID), Data: m.Data, ExpectScreenHash: validUTF8(m.ExpectScreenHash)}}
	case MsgCaptureRequest:
		env.Msg = &wirepb.ClientMessage_CaptureRequest{CaptureRequest: &wirepb.MsgCaptureRequest{PaneId: int32(m.PaneID), Scrollback: m.Scrollback, Lines: int32(m.Lines)}}
	case MsgClosePaneRequest:
		env.Msg = &wirepb.ClientMessage_ClosePaneRequest{ClosePaneRequest: &wirepb.MsgClosePaneRequest{PaneId: int32(m.PaneID)}}
	case MsgRenamePaneRequest:
		env.Msg = &wirepb.ClientMessage_RenamePaneRequest{
			RenamePaneRequest: &wirepb.MsgRenamePaneRequest{
				PaneId: int32(m.PaneID),
				Title:  validUTF8(m.Title),
				Clear:  m.Clear,
			},
		}
	case MsgDumpPaneRequest:
		env.Msg = &wirepb.ClientMessage_DumpPaneRequest{
			DumpPaneRequest: &wirepb.MsgDumpPaneRequest{
				PaneId:     int32(m.PaneID),
				Scrollback: m.Scrollback,
				Offset:     int32(m.Offset),
				Limit:      int32(m.Limit),
				TailLines:  int32(m.TailLines),
				Ansi:       m.ANSI,
				CountOnly:  m.CountOnly,
			},
		}
	case MsgPipePaneRequest:
		env.Msg = &wirepb.ClientMessage_PipePaneRequest{
			PipePaneRequest: &wirepb.MsgPipePaneRequest{
				PaneId: int32(m.PaneID),
			},
		}
	case MsgFollow:
		env.Msg = &wirepb.ClientMessage_Follow{Follow: &wirepb.MsgFollow{LeaderId: int32(m.LeaderID)}}
	case MsgFollowReport:
		env.Msg = &wirepb.ClientMessage_FollowReport{FollowReport: &wirepb.MsgFollowReport{
			PaneId: int32(m.PaneID), ScrollOffset: int32(m.ScrollOffset), ScrollSet: m.ScrollSet,
		}}
	case MsgMovePaneRequest:
		env.Msg = &wirepb.ClientMessage_MovePaneRequest{
			MovePaneRequest: &wirepb.MsgMovePaneRequest{
				PaneId:        int32(m.PaneID),
				TargetSession: validUTF8(m.TargetSession),
				AfterPaneId:   int32(m.AfterPaneID),
			},
		}
	case MsgSetPaneStatusRequest:
		env.Msg = &wirepb.ClientMessage_SetPaneStatusRequest{
			SetPaneStatusRequest: &wirepb.MsgSetPaneStatusRequest{
				PaneId: int32(m.PaneID),
				Status: wirepb.PaneStatus(m.Status),
				Clear:  m.Clear,
			},
		}
	case MsgWaitOutputRequest:
		env.Msg = &wirepb.ClientMessage_WaitOutputRequest{
			WaitOutputRequest: &wirepb.MsgWaitOutputRequest{
				PaneId: int32(m.PaneID),
				Match:  validUTF8(m.Match),
				Regex:  validUTF8(m.Regex),
				Lines:  int32(m.Lines),
			},
		}
	case MsgWaitStatusRequest:
		until := make([]wirepb.PaneStatus, len(m.Until))
		for i, st := range m.Until {
			until[i] = wirepb.PaneStatus(st)
		}
		env.Msg = &wirepb.ClientMessage_WaitStatusRequest{
			WaitStatusRequest: &wirepb.MsgWaitStatusRequest{
				PaneId: int32(m.PaneID),
				Until:  until,
			},
		}
	case MsgShowClipboardRequest:
		env.Msg = &wirepb.ClientMessage_ShowClipboardRequest{ShowClipboardRequest: &wirepb.MsgShowClipboardRequest{}}
	case MsgWaitRequest:
		env.Msg = &wirepb.ClientMessage_WaitRequest{WaitRequest: &wirepb.MsgWaitRequest{PaneId: int32(m.PaneID)}}
	case MsgUpgradeRequest:
		env.Msg = &wirepb.ClientMessage_UpgradeRequest{UpgradeRequest: &wirepb.MsgUpgradeRequest{BinPath: validUTF8(m.BinPath)}}
	case MsgSaveMacros:
		env.Msg = &wirepb.ClientMessage_SaveMacros{SaveMacros: &wirepb.MsgSaveMacros{Macros: encodeMacros(m.Macros)}}
	case MsgSubscribe:
		panes := make([]int32, len(m.Panes))
		for i, id := range m.Panes {
			panes[i] = int32(id)
		}
		env.Msg = &wirepb.ClientMessage_Subscribe{Subscribe: &wirepb.MsgSubscribe{Panes: panes}}
	case MsgWebServerControlRequest:
		env.Msg = &wirepb.ClientMessage_WebServerControlRequest{
			WebServerControlRequest: &wirepb.MsgWebServerControlRequest{
				Action:      wirepb.WebServerAction(m.Action),
				Addr:        validUTF8(m.Addr),
				Token:       validUTF8(m.Token),
				RotateToken: m.RotateToken,
				DisableTls:  m.DisableTLS,
				EnableTls:   m.EnableTLS,
			},
		}
	default:
		return nil, fmt.Errorf("unsupported client message %T", msg)
	}
	return proto.Marshal(env)
}

func UnmarshalClient(data []byte) (any, error) {
	var env wirepb.ClientMessage
	if err := proto.Unmarshal(data, &env); err != nil {
		return nil, err
	}
	switch m := env.Msg.(type) {
	case *wirepb.ClientMessage_Attach:
		return MsgAttach{Cols: int(m.Attach.Cols), Rows: int(m.Attach.Rows)}, nil
	case *wirepb.ClientMessage_Verb:
		var widths map[int]int
		if m.Verb.Widths != nil {
			widths = make(map[int]int, len(m.Verb.Widths))
			for id, width := range m.Verb.Widths {
				widths[int(id)] = int(width)
			}
		}
		return MsgVerb{Verb: VerbType(m.Verb.Verb), PaneID: int(m.Verb.PaneId), Widths: widths}, nil
	case *wirepb.ClientMessage_SetPaneWidth:
		return MsgSetPaneWidth{PaneID: int(m.SetPaneWidth.PaneId), Width: int(m.SetPaneWidth.Width)}, nil
	case *wirepb.ClientMessage_Mouse:
		return MsgMouse{PaneID: int(m.Mouse.PaneId), Kind: MouseKind(m.Mouse.Kind), X: int(m.Mouse.X), Y: int(m.Mouse.Y), Button: int(m.Mouse.Button), Mod: int(m.Mouse.Mod)}, nil
	case *wirepb.ClientMessage_Input:
		return MsgInput{PaneID: int(m.Input.PaneId), Key: decodeKey(m.Input.Key), Data: m.Input.Data, Paste: m.Input.Paste}, nil
	case *wirepb.ClientMessage_Resize:
		return MsgResize{Cols: int(m.Resize.Cols), Rows: int(m.Resize.Rows)}, nil
	case *wirepb.ClientMessage_Scroll:
		return MsgScroll{PaneID: int(m.Scroll.PaneId), Delta: int(m.Scroll.Delta), SetAbsolute: m.Scroll.SetAbsolute, Offset: int(m.Scroll.Offset), AnchorHistory: m.Scroll.AnchorHistory, HistoryLen: int(m.Scroll.HistoryLen)}, nil
	case *wirepb.ClientMessage_HistoryRequest:
		return MsgHistoryRequest{PaneID: int(m.HistoryRequest.PaneId)}, nil
	case *wirepb.ClientMessage_PaneResync:
		return MsgPaneResync{PaneID: int(m.PaneResync.PaneId)}, nil
	case *wirepb.ClientMessage_Detach:
		return MsgDetach{}, nil
	case *wirepb.ClientMessage_Shutdown:
		return MsgShutdown{}, nil
	case *wirepb.ClientMessage_StatusRequest:
		return MsgStatusRequest{}, nil
	case *wirepb.ClientMessage_TrafficRequest:
		return MsgTrafficRequest{}, nil
	case *wirepb.ClientMessage_SplitRequest:
		return MsgSplitRequest{Command: m.SplitRequest.Command, Cwd: m.SplitRequest.Cwd, AfterPaneID: int(m.SplitRequest.AfterPaneId), Keep: m.SplitRequest.Keep, Label: m.SplitRequest.Label}, nil
	case *wirepb.ClientMessage_SendInputRequest:
		return MsgSendInputRequest{PaneID: int(m.SendInputRequest.PaneId), Data: m.SendInputRequest.Data, ExpectScreenHash: m.SendInputRequest.ExpectScreenHash}, nil
	case *wirepb.ClientMessage_CaptureRequest:
		return MsgCaptureRequest{PaneID: int(m.CaptureRequest.PaneId), Scrollback: m.CaptureRequest.Scrollback, Lines: int(m.CaptureRequest.Lines)}, nil
	case *wirepb.ClientMessage_ClosePaneRequest:
		return MsgClosePaneRequest{PaneID: int(m.ClosePaneRequest.PaneId)}, nil
	case *wirepb.ClientMessage_RenamePaneRequest:
		return MsgRenamePaneRequest{
			PaneID: int(m.RenamePaneRequest.PaneId),
			Title:  m.RenamePaneRequest.Title,
			Clear:  m.RenamePaneRequest.Clear,
		}, nil
	case *wirepb.ClientMessage_DumpPaneRequest:
		return MsgDumpPaneRequest{
			PaneID:     int(m.DumpPaneRequest.PaneId),
			Scrollback: m.DumpPaneRequest.Scrollback,
			Offset:     int(m.DumpPaneRequest.Offset),
			Limit:      int(m.DumpPaneRequest.Limit),
			TailLines:  int(m.DumpPaneRequest.TailLines),
			ANSI:       m.DumpPaneRequest.Ansi,
			CountOnly:  m.DumpPaneRequest.CountOnly,
		}, nil
	case *wirepb.ClientMessage_PipePaneRequest:
		return MsgPipePaneRequest{
			PaneID: int(m.PipePaneRequest.PaneId),
		}, nil
	case *wirepb.ClientMessage_Follow:
		return MsgFollow{LeaderID: int(m.Follow.LeaderId)}, nil
	case *wirepb.ClientMessage_FollowReport:
		return MsgFollowReport{
			PaneID:       int(m.FollowReport.PaneId),
			ScrollOffset: int(m.FollowReport.ScrollOffset),
			ScrollSet:    m.FollowReport.ScrollSet,
		}, nil
	case *wirepb.ClientMessage_MovePaneRequest:
		return MsgMovePaneRequest{
			PaneID:        int(m.MovePaneRequest.PaneId),
			TargetSession: m.MovePaneRequest.TargetSession,
			AfterPaneID:   int(m.MovePaneRequest.AfterPaneId),
		}, nil
	case *wirepb.ClientMessage_SetPaneStatusRequest:
		return MsgSetPaneStatusRequest{
			PaneID: int(m.SetPaneStatusRequest.PaneId),
			Status: PaneStatus(m.SetPaneStatusRequest.Status),
			Clear:  m.SetPaneStatusRequest.Clear,
		}, nil
	case *wirepb.ClientMessage_WaitOutputRequest:
		return MsgWaitOutputRequest{
			PaneID: int(m.WaitOutputRequest.PaneId),
			Match:  m.WaitOutputRequest.Match,
			Regex:  m.WaitOutputRequest.Regex,
			Lines:  int(m.WaitOutputRequest.Lines),
		}, nil
	case *wirepb.ClientMessage_WaitStatusRequest:
		until := make([]PaneStatus, len(m.WaitStatusRequest.Until))
		for i, st := range m.WaitStatusRequest.Until {
			until[i] = PaneStatus(st)
		}
		return MsgWaitStatusRequest{
			PaneID: int(m.WaitStatusRequest.PaneId),
			Until:  until,
		}, nil
	case *wirepb.ClientMessage_ShowClipboardRequest:
		return MsgShowClipboardRequest{}, nil
	case *wirepb.ClientMessage_WaitRequest:
		return MsgWaitRequest{PaneID: int(m.WaitRequest.PaneId)}, nil
	case *wirepb.ClientMessage_UpgradeRequest:
		return MsgUpgradeRequest{BinPath: m.UpgradeRequest.BinPath}, nil
	case *wirepb.ClientMessage_SaveMacros:
		return MsgSaveMacros{Macros: decodeMacros(m.SaveMacros.Macros)}, nil
	case *wirepb.ClientMessage_Subscribe:
		panes := make([]int, len(m.Subscribe.Panes))
		for i, id := range m.Subscribe.Panes {
			panes[i] = int(id)
		}
		return MsgSubscribe{Panes: panes}, nil
	case *wirepb.ClientMessage_WebServerControlRequest:
		return MsgWebServerControlRequest{
			Action:      WebServerAction(m.WebServerControlRequest.Action),
			Addr:        m.WebServerControlRequest.Addr,
			Token:       m.WebServerControlRequest.Token,
			RotateToken: m.WebServerControlRequest.RotateToken,
			DisableTLS:  m.WebServerControlRequest.DisableTls,
			EnableTLS:   m.WebServerControlRequest.EnableTls,
		}, nil
	default:
		return nil, fmt.Errorf("unknown client message %T", env.Msg)
	}
}

func MarshalServer(msg any) ([]byte, error) {
	env := &wirepb.ServerMessage{}
	switch m := msg.(type) {
	case MsgLayoutSnapshot:
		snap := &wirepb.MsgLayoutSnapshot{SessionCwd: validUTF8(m.SessionCWD), AttachedClients: int32(m.AttachedClients)}
		for _, c := range m.Columns {
			snap.Columns = append(snap.Columns, &wirepb.ColumnData{PaneId: int32(c.PaneID), Width: int32(c.Width), Height: int32(c.Height), Pinned: c.Pinned, Collapsed: c.Collapsed})
		}
		if m.PaneStatuses != nil {
			snap.PaneStatuses = make(map[int32]wirepb.PaneStatus, len(m.PaneStatuses))
			for id, status := range m.PaneStatuses {
				snap.PaneStatuses[int32(id)] = wirepb.PaneStatus(status)
			}
		}
		if m.PaneTitles != nil {
			snap.PaneTitles = make(map[int32]string, len(m.PaneTitles))
			for id, title := range m.PaneTitles {
				snap.PaneTitles[int32(id)] = validUTF8(title)
			}
		}
		if m.PaneScreenHashes != nil {
			snap.PaneScreenHashes = make(map[int32]string, len(m.PaneScreenHashes))
			for id, hash := range m.PaneScreenHashes {
				snap.PaneScreenHashes[int32(id)] = validUTF8(hash)
			}
		}
		if m.PaneActivities != nil {
			snap.PaneActivities = make(map[int32]*wirepb.PaneActivity, len(m.PaneActivities))
			for id, a := range m.PaneActivities {
				snap.PaneActivities[int32(id)] = &wirepb.PaneActivity{
					State:       wirepb.PaneStatus(a.State),
					Kind:        validUTF8(a.Kind),
					App:         validUTF8(a.App),
					Title:       validUTF8(a.Title),
					Msg:         validUTF8(a.Msg),
					Progress:    int32(a.Progress),
					HasProgress: a.HasProgress,
					Children:    int32(a.Children),
				}
			}
		}
		env.Msg = &wirepb.ServerMessage_LayoutSnapshot{LayoutSnapshot: snap}
	case MsgPaneCreated:
		env.Msg = &wirepb.ServerMessage_PaneCreated{PaneCreated: &wirepb.MsgPaneCreated{PaneId: int32(m.PaneID)}}
	case MsgHistorySnapshot:
		rows := make([]string, len(m.Rows))
		for i, row := range m.Rows {
			rows[i] = validUTF8(row)
		}
		env.Msg = &wirepb.ServerMessage_HistorySnapshot{HistorySnapshot: &wirepb.MsgHistorySnapshot{PaneId: int32(m.PaneID), ScrollbackLen: int32(m.ScrollbackLen), Rows: rows}}
	case MsgPaneUpdate:
		update := &wirepb.MsgPaneUpdate{
			PaneId:        int32(m.PaneID),
			Generation:    m.Generation,
			Cols:          int32(m.Cols),
			Rows:          int32(m.Rows),
			CursorX:       int32(m.CursorX),
			CursorY:       int32(m.CursorY),
			CursorVisible: m.CursorVisible,
			MouseTracking: m.MouseTracking,
			ScrollOffset:  int32(m.ScrollOffset),
			ScrollbackLen: int32(m.ScrollbackLen),
			UnreadOutput:  m.UnreadOutput,
			Links:         sanitizeLinks(m.Links),
		}
		for i, line := range m.Lines {
			wrapped := false
			if i < len(m.WrappedLines) {
				wrapped = m.WrappedLines[i]
			}
			update.Lines = append(update.Lines, &wirepb.LineData{Cells: encodeLine(line), Wrapped: wrapped})
		}
		env.Msg = &wirepb.ServerMessage_PaneUpdate{PaneUpdate: update}
	case MsgPanePatch:
		patch := &wirepb.MsgPanePatch{
			PaneId:         int32(m.PaneID),
			Cols:           int32(m.Cols),
			Rows:           int32(m.Rows),
			BaseGeneration: m.BaseGeneration,
			Generation:     m.Generation,
			ShiftRows:      int32(m.ShiftRows),
			CursorX:        int32(m.CursorX),
			CursorY:        int32(m.CursorY),
			CursorVisible:  m.CursorVisible,
			MouseTracking:  m.MouseTracking,
			ScrollOffset:   int32(m.ScrollOffset),
			ScrollbackLen:  int32(m.ScrollbackLen),
			UnreadOutput:   m.UnreadOutput,
			Links:          sanitizeLinks(m.Links),
		}
		for _, row := range m.ChangedRows {
			patch.ChangedRows = append(patch.ChangedRows, &wirepb.PaneRow{
				Y:       int32(row.Y),
				Cells:   encodeLine(row.Cells),
				Wrapped: row.Wrapped,
			})
		}
		env.Msg = &wirepb.ServerMessage_PanePatch{PanePatch: patch}
	case MsgPaneClosed:
		env.Msg = &wirepb.ServerMessage_PaneClosed{PaneClosed: &wirepb.MsgPaneClosed{PaneId: int32(m.PaneID), ExitCode: int32(m.ExitCode)}}
	case MsgPaneMetadata:
		meta := &wirepb.MsgPaneMetadata{
			PaneId:   int32(m.PaneID),
			Cwd:      validUTF8(m.CWD),
			Exited:   m.Exited,
			ExitCode: int32(m.ExitCode),
		}
		if m.UserVars != nil {
			meta.UserVars = make(map[string]string, len(m.UserVars))
			for k, v := range m.UserVars {
				meta.UserVars[validUTF8(k)] = validUTF8(v)
			}
		}
		env.Msg = &wirepb.ServerMessage_PaneMetadata{PaneMetadata: meta}
	case MsgTrafficStats:
		stats := &wirepb.MsgTrafficStats{UptimeMillis: m.UptimeMillis, TimingEnabled: m.TimingEnabled, Departed: encodeClientTraffic(m.Departed), Render: encodeTiming(m.Render), BuildPatch: encodeTiming(m.BuildPatch)}
		for _, c := range m.Clients {
			stats.Clients = append(stats.Clients, encodeClientTraffic(c))
		}
		env.Msg = &wirepb.ServerMessage_TrafficStats{TrafficStats: stats}
	case MsgFocusPane:
		env.Msg = &wirepb.ServerMessage_FocusPane{FocusPane: &wirepb.MsgFocusPane{PaneId: int32(m.PaneID)}}
	case MsgSplitResponse:
		env.Msg = &wirepb.ServerMessage_SplitResponse{SplitResponse: &wirepb.MsgSplitResponse{PaneId: int32(m.PaneID), Error: validUTF8(m.Error)}}
	case MsgSendInputResponse:
		env.Msg = &wirepb.ServerMessage_SendInputResponse{SendInputResponse: &wirepb.MsgSendInputResponse{PaneId: int32(m.PaneID), Error: validUTF8(m.Error), ScreenHash: validUTF8(m.ScreenHash), Changed: m.Changed, Tail: validUTF8(m.Tail)}}
	case MsgCaptureResponse:
		env.Msg = &wirepb.ServerMessage_CaptureResponse{CaptureResponse: &wirepb.MsgCaptureResponse{PaneId: int32(m.PaneID), Text: validUTF8(m.Text), Error: validUTF8(m.Error)}}
	case MsgClosePaneResponse:
		env.Msg = &wirepb.ServerMessage_ClosePaneResponse{ClosePaneResponse: &wirepb.MsgClosePaneResponse{PaneId: int32(m.PaneID), Error: validUTF8(m.Error)}}
	case MsgRenamePaneResponse:
		env.Msg = &wirepb.ServerMessage_RenamePaneResponse{
			RenamePaneResponse: &wirepb.MsgRenamePaneResponse{
				PaneId: int32(m.PaneID),
				Error:  validUTF8(m.Error),
			},
		}
	case MsgDumpPaneResponse:
		env.Msg = &wirepb.ServerMessage_DumpPaneResponse{
			DumpPaneResponse: &wirepb.MsgDumpPaneResponse{
				PaneId:     int32(m.PaneID),
				Text:       validUTF8(m.Text),
				Error:      validUTF8(m.Error),
				TotalLines: int32(m.TotalLines),
				Offset:     int32(m.Offset),
				Lines:      int32(m.Lines),
				ScreenHash: validUTF8(m.ScreenHash),
			},
		}
	case MsgPipePaneResponse:
		env.Msg = &wirepb.ServerMessage_PipePaneResponse{
			PipePaneResponse: &wirepb.MsgPipePaneResponse{
				PaneId: int32(m.PaneID),
				Data:   m.Data,
				Closed: m.Closed,
				Error:  validUTF8(m.Error),
			},
		}
	case MsgFollowState:
		env.Msg = &wirepb.ServerMessage_FollowState{FollowState: &wirepb.MsgFollowState{
			LeaderId: int32(m.LeaderID), LeaderPane: int32(m.LeaderPane), Error: validUTF8(m.Error),
		}}
	case MsgFollowInfo:
		env.Msg = &wirepb.ServerMessage_FollowInfo{FollowInfo: &wirepb.MsgFollowInfo{Followers: int32(m.Followers)}}
	case MsgMovePaneResponse:
		env.Msg = &wirepb.ServerMessage_MovePaneResponse{
			MovePaneResponse: &wirepb.MsgMovePaneResponse{
				PaneId:       int32(m.PaneID),
				TargetPaneId: int32(m.TargetPaneID),
				Error:        validUTF8(m.Error),
			},
		}
	case MsgSetPaneStatusResponse:
		env.Msg = &wirepb.ServerMessage_SetPaneStatusResponse{
			SetPaneStatusResponse: &wirepb.MsgSetPaneStatusResponse{
				PaneId: int32(m.PaneID),
				Error:  validUTF8(m.Error),
			},
		}
	case MsgWaitOutputResponse:
		env.Msg = &wirepb.ServerMessage_WaitOutputResponse{
			WaitOutputResponse: &wirepb.MsgWaitOutputResponse{
				PaneId:      int32(m.PaneID),
				MatchedLine: validUTF8(m.MatchedLine),
				Error:       validUTF8(m.Error),
			},
		}
	case MsgWaitStatusResponse:
		env.Msg = &wirepb.ServerMessage_WaitStatusResponse{
			WaitStatusResponse: &wirepb.MsgWaitStatusResponse{
				PaneId: int32(m.PaneID),
				Status: wirepb.PaneStatus(m.Status),
				Error:  validUTF8(m.Error),
			},
		}
	case MsgWaitResponse:
		env.Msg = &wirepb.ServerMessage_WaitResponse{WaitResponse: &wirepb.MsgWaitResponse{PaneId: int32(m.PaneID), ExitCode: int32(m.ExitCode), Error: validUTF8(m.Error)}}
	case MsgUpgradeResponse:
		env.Msg = &wirepb.ServerMessage_UpgradeResponse{UpgradeResponse: &wirepb.MsgUpgradeResponse{Error: validUTF8(m.Error)}}
	case MsgMacrosSnapshot:
		env.Msg = &wirepb.ServerMessage_MacrosSnapshot{MacrosSnapshot: &wirepb.MsgMacrosSnapshot{Macros: encodeMacros(m.Macros)}}
	case MsgWebServerControlResponse:
		env.Msg = &wirepb.ServerMessage_WebServerControlResponse{
			WebServerControlResponse: &wirepb.MsgWebServerControlResponse{
				Running:    m.Running,
				Addr:       validUTF8(m.Addr),
				Url:        validUTF8(m.URL),
				TlsEnabled: m.TLSEnabled,
				Token:      validUTF8(m.Token),
				Error:      validUTF8(m.Error),
				Warning:    validUTF8(m.Warning),
			},
		}
	case MsgConfigSnapshot:
		presets := make([]int32, len(m.WidthPresets))
		for i, p := range m.WidthPresets {
			presets[i] = int32(p)
		}
		env.Msg = &wirepb.ServerMessage_ConfigSnapshot{
			ConfigSnapshot: &wirepb.MsgConfigSnapshot{
				WidthPresets:   presets,
				MinColumnWidth: int32(m.MinColumnWidth),
				MaxColumnWidth: int32(m.MaxColumnWidth),
				Bindings:       encodeKeyBindings(m.Bindings),
			},
		}
	case MsgPaneNotification:
		env.Msg = &wirepb.ServerMessage_PaneNotification{
			PaneNotification: &wirepb.MsgPaneNotification{
				PaneId:  int32(m.PaneID),
				Title:   validUTF8(m.Title),
				Message: validUTF8(m.Message),
			},
		}
	case MsgEvent:
		env.Msg = &wirepb.ServerMessage_Event{
			Event: &wirepb.MsgEvent{
				Type:     validUTF8(string(m.Type)),
				PaneId:   int32(m.PaneID),
				Title:    validUTF8(m.Title),
				Status:   wirepb.PaneStatus(m.Status),
				ExitCode: int32(m.ExitCode),
				Dropped:  int32(m.Dropped),
			},
		}
	case MsgPaneClipboard:
		env.Msg = &wirepb.ServerMessage_PaneClipboard{
			PaneClipboard: &wirepb.MsgPaneClipboard{
				PaneId: int32(m.PaneID),
				Title:  validUTF8(m.Title),
				Text:   validUTF8(m.Text),
			},
		}
	case MsgShowClipboardResponse:
		env.Msg = &wirepb.ServerMessage_ShowClipboardResponse{
			ShowClipboardResponse: &wirepb.MsgShowClipboardResponse{
				PaneId:    int32(m.PaneID),
				Title:     validUTF8(m.Title),
				Text:      validUTF8(m.Text),
				UnixMilli: m.UnixMilli,
				Error:     validUTF8(m.Error),
			},
		}
	default:
		return nil, fmt.Errorf("unsupported server message %T", msg)
	}
	return proto.Marshal(env)
}

func UnmarshalServer(data []byte) (any, error) {
	var env wirepb.ServerMessage
	if err := proto.Unmarshal(data, &env); err != nil {
		return nil, err
	}
	switch m := env.Msg.(type) {
	case *wirepb.ServerMessage_LayoutSnapshot:
		src := m.LayoutSnapshot
		snap := MsgLayoutSnapshot{SessionCWD: src.SessionCwd, AttachedClients: int(src.AttachedClients)}
		for _, c := range src.Columns {
			snap.Columns = append(snap.Columns, ColumnData{PaneID: int(c.PaneId), Width: int(c.Width), Height: int(c.Height), Pinned: c.Pinned, Collapsed: c.Collapsed})
		}
		if src.PaneStatuses != nil {
			snap.PaneStatuses = make(map[int]PaneStatus, len(src.PaneStatuses))
			for id, status := range src.PaneStatuses {
				snap.PaneStatuses[int(id)] = PaneStatus(status)
			}
		}
		if src.PaneTitles != nil {
			snap.PaneTitles = make(map[int]string, len(src.PaneTitles))
			for id, title := range src.PaneTitles {
				snap.PaneTitles[int(id)] = title
			}
		}
		if src.PaneScreenHashes != nil {
			snap.PaneScreenHashes = make(map[int]string, len(src.PaneScreenHashes))
			for id, hash := range src.PaneScreenHashes {
				snap.PaneScreenHashes[int(id)] = hash
			}
		}
		if src.PaneActivities != nil {
			snap.PaneActivities = make(map[int]PaneActivity, len(src.PaneActivities))
			for id, a := range src.PaneActivities {
				snap.PaneActivities[int(id)] = PaneActivity{
					State:       PaneStatus(a.State),
					Kind:        a.Kind,
					App:         a.App,
					Title:       a.Title,
					Msg:         a.Msg,
					Progress:    int(a.Progress),
					HasProgress: a.HasProgress,
					Children:    int(a.Children),
				}
			}
		}
		return snap, nil
	case *wirepb.ServerMessage_PaneCreated:
		return MsgPaneCreated{PaneID: int(m.PaneCreated.PaneId)}, nil
	case *wirepb.ServerMessage_HistorySnapshot:
		return MsgHistorySnapshot{PaneID: int(m.HistorySnapshot.PaneId), ScrollbackLen: int(m.HistorySnapshot.ScrollbackLen), Rows: m.HistorySnapshot.Rows}, nil
	case *wirepb.ServerMessage_PaneUpdate:
		src := m.PaneUpdate
		update := MsgPaneUpdate{
			PaneID:        int(src.PaneId),
			Generation:    src.Generation,
			Cols:          int(src.Cols),
			Rows:          int(src.Rows),
			CursorX:       int(src.CursorX),
			CursorY:       int(src.CursorY),
			CursorVisible: src.CursorVisible,
			MouseTracking: src.MouseTracking,
			ScrollOffset:  int(src.ScrollOffset),
			ScrollbackLen: int(src.ScrollbackLen),
			UnreadOutput:  src.UnreadOutput,
		}
		if len(src.Links) > 0 {
			update.Links = src.Links
		}
		update.Lines = make([]LineData, 0, len(src.Lines))
		update.WrappedLines = make([]bool, len(src.Lines))
		for i, row := range src.Lines {
			update.Lines = append(update.Lines, decodeLine(row.Cells))
			update.WrappedLines[i] = row.Wrapped
		}
		return update, nil
	case *wirepb.ServerMessage_PanePatch:
		src := m.PanePatch
		patch := MsgPanePatch{
			PaneID:         int(src.PaneId),
			Cols:           int(src.Cols),
			Rows:           int(src.Rows),
			BaseGeneration: src.BaseGeneration,
			Generation:     src.Generation,
			ShiftRows:      int(src.ShiftRows),
			CursorX:        int(src.CursorX),
			CursorY:        int(src.CursorY),
			CursorVisible:  src.CursorVisible,
			MouseTracking:  src.MouseTracking,
			ScrollOffset:   int(src.ScrollOffset),
			ScrollbackLen:  int(src.ScrollbackLen),
			UnreadOutput:   src.UnreadOutput,
		}
		if len(src.Links) > 0 {
			patch.Links = src.Links
		}
		for _, row := range src.ChangedRows {
			patch.ChangedRows = append(patch.ChangedRows, PaneRow{
				Y:       int(row.Y),
				Cells:   decodeLine(row.Cells),
				Wrapped: row.Wrapped,
			})
		}
		return patch, nil
	case *wirepb.ServerMessage_PaneClosed:
		return MsgPaneClosed{PaneID: int(m.PaneClosed.PaneId), ExitCode: int(m.PaneClosed.ExitCode)}, nil
	case *wirepb.ServerMessage_PaneMetadata:
		src := m.PaneMetadata
		meta := MsgPaneMetadata{
			PaneID:   int(src.PaneId),
			CWD:      src.Cwd,
			Exited:   src.Exited,
			ExitCode: int(src.ExitCode),
		}
		if src.UserVars != nil {
			meta.UserVars = make(map[string]string, len(src.UserVars))
			for k, v := range src.UserVars {
				meta.UserVars[k] = v
			}
		}
		return meta, nil
	case *wirepb.ServerMessage_TrafficStats:
		src := m.TrafficStats
		stats := MsgTrafficStats{UptimeMillis: src.UptimeMillis, TimingEnabled: src.TimingEnabled, Departed: decodeClientTraffic(src.Departed), Render: decodeTiming(src.Render), BuildPatch: decodeTiming(src.BuildPatch)}
		for _, c := range src.Clients {
			stats.Clients = append(stats.Clients, decodeClientTraffic(c))
		}
		return stats, nil
	case *wirepb.ServerMessage_FocusPane:
		return MsgFocusPane{PaneID: int(m.FocusPane.PaneId)}, nil
	case *wirepb.ServerMessage_SplitResponse:
		return MsgSplitResponse{PaneID: int(m.SplitResponse.PaneId), Error: m.SplitResponse.Error}, nil
	case *wirepb.ServerMessage_SendInputResponse:
		return MsgSendInputResponse{
			PaneID:     int(m.SendInputResponse.PaneId),
			Error:      m.SendInputResponse.Error,
			ScreenHash: m.SendInputResponse.ScreenHash,
			Changed:    m.SendInputResponse.Changed,
			Tail:       m.SendInputResponse.Tail,
		}, nil
	case *wirepb.ServerMessage_CaptureResponse:
		return MsgCaptureResponse{PaneID: int(m.CaptureResponse.PaneId), Text: m.CaptureResponse.Text, Error: m.CaptureResponse.Error}, nil
	case *wirepb.ServerMessage_ClosePaneResponse:
		return MsgClosePaneResponse{PaneID: int(m.ClosePaneResponse.PaneId), Error: m.ClosePaneResponse.Error}, nil
	case *wirepb.ServerMessage_WaitResponse:
		return MsgWaitResponse{PaneID: int(m.WaitResponse.PaneId), ExitCode: int(m.WaitResponse.ExitCode), Error: m.WaitResponse.Error}, nil
	case *wirepb.ServerMessage_UpgradeResponse:
		return MsgUpgradeResponse{Error: m.UpgradeResponse.Error}, nil
	case *wirepb.ServerMessage_MacrosSnapshot:
		return MsgMacrosSnapshot{Macros: decodeMacros(m.MacrosSnapshot.Macros)}, nil
	case *wirepb.ServerMessage_WebServerControlResponse:
		return MsgWebServerControlResponse{
			Running:    m.WebServerControlResponse.Running,
			Addr:       m.WebServerControlResponse.Addr,
			URL:        m.WebServerControlResponse.Url,
			TLSEnabled: m.WebServerControlResponse.TlsEnabled,
			Token:      m.WebServerControlResponse.Token,
			Error:      m.WebServerControlResponse.Error,
			Warning:    m.WebServerControlResponse.Warning,
		}, nil
	case *wirepb.ServerMessage_ConfigSnapshot:
		presets := make([]int, len(m.ConfigSnapshot.WidthPresets))
		for i, p := range m.ConfigSnapshot.WidthPresets {
			presets[i] = int(p)
		}
		return MsgConfigSnapshot{
			WidthPresets:   presets,
			MinColumnWidth: int(m.ConfigSnapshot.MinColumnWidth),
			MaxColumnWidth: int(m.ConfigSnapshot.MaxColumnWidth),
			Bindings:       decodeKeyBindings(m.ConfigSnapshot.Bindings),
		}, nil
	case *wirepb.ServerMessage_PaneNotification:
		return MsgPaneNotification{
			PaneID:  int(m.PaneNotification.PaneId),
			Title:   m.PaneNotification.Title,
			Message: m.PaneNotification.Message,
		}, nil
	case *wirepb.ServerMessage_RenamePaneResponse:
		return MsgRenamePaneResponse{
			PaneID: int(m.RenamePaneResponse.PaneId),
			Error:  m.RenamePaneResponse.Error,
		}, nil
	case *wirepb.ServerMessage_DumpPaneResponse:
		return MsgDumpPaneResponse{
			PaneID:     int(m.DumpPaneResponse.PaneId),
			Text:       m.DumpPaneResponse.Text,
			Error:      m.DumpPaneResponse.Error,
			TotalLines: int(m.DumpPaneResponse.TotalLines),
			Offset:     int(m.DumpPaneResponse.Offset),
			Lines:      int(m.DumpPaneResponse.Lines),
			ScreenHash: m.DumpPaneResponse.ScreenHash,
		}, nil
	case *wirepb.ServerMessage_PipePaneResponse:
		return MsgPipePaneResponse{
			PaneID: int(m.PipePaneResponse.PaneId),
			Data:   m.PipePaneResponse.Data,
			Closed: m.PipePaneResponse.Closed,
			Error:  m.PipePaneResponse.Error,
		}, nil
	case *wirepb.ServerMessage_FollowState:
		return MsgFollowState{
			LeaderID:   int(m.FollowState.LeaderId),
			LeaderPane: int(m.FollowState.LeaderPane),
			Error:      m.FollowState.Error,
		}, nil
	case *wirepb.ServerMessage_FollowInfo:
		return MsgFollowInfo{Followers: int(m.FollowInfo.Followers)}, nil
	case *wirepb.ServerMessage_MovePaneResponse:
		return MsgMovePaneResponse{
			PaneID:       int(m.MovePaneResponse.PaneId),
			TargetPaneID: int(m.MovePaneResponse.TargetPaneId),
			Error:        m.MovePaneResponse.Error,
		}, nil
	case *wirepb.ServerMessage_SetPaneStatusResponse:
		return MsgSetPaneStatusResponse{
			PaneID: int(m.SetPaneStatusResponse.PaneId),
			Error:  m.SetPaneStatusResponse.Error,
		}, nil
	case *wirepb.ServerMessage_WaitOutputResponse:
		return MsgWaitOutputResponse{
			PaneID:      int(m.WaitOutputResponse.PaneId),
			MatchedLine: m.WaitOutputResponse.MatchedLine,
			Error:       m.WaitOutputResponse.Error,
		}, nil
	case *wirepb.ServerMessage_WaitStatusResponse:
		return MsgWaitStatusResponse{
			PaneID: int(m.WaitStatusResponse.PaneId),
			Status: PaneStatus(m.WaitStatusResponse.Status),
			Error:  m.WaitStatusResponse.Error,
		}, nil
	case *wirepb.ServerMessage_Event:
		return MsgEvent{
			Type:     EventType(m.Event.Type),
			PaneID:   int(m.Event.PaneId),
			Title:    m.Event.Title,
			Status:   PaneStatus(m.Event.Status),
			ExitCode: int(m.Event.ExitCode),
			Dropped:  int(m.Event.Dropped),
		}, nil
	case *wirepb.ServerMessage_PaneClipboard:
		return MsgPaneClipboard{
			PaneID: int(m.PaneClipboard.PaneId),
			Title:  m.PaneClipboard.Title,
			Text:   m.PaneClipboard.Text,
		}, nil
	case *wirepb.ServerMessage_ShowClipboardResponse:
		return MsgShowClipboardResponse{
			PaneID:    int(m.ShowClipboardResponse.PaneId),
			Title:     m.ShowClipboardResponse.Title,
			Text:      m.ShowClipboardResponse.Text,
			UnixMilli: m.ShowClipboardResponse.UnixMilli,
			Error:     m.ShowClipboardResponse.Error,
		}, nil
	default:
		return nil, fmt.Errorf("unknown server message %T", env.Msg)
	}
}

// validUTF8 returns s unchanged when it is valid UTF-8, the common case,
// and otherwise replaces each invalid byte sequence with U+FFFD. Protobuf
// string fields refuse invalid UTF-8, and one bad pane title used to make
// a whole snapshot unencodable (#175).
func validUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}

func sanitizeLinks(links []string) []string {
	if len(links) == 0 {
		return nil
	}
	out := make([]string, len(links))
	for i, l := range links {
		out[i] = validUTF8(l)
	}
	return out
}

// encodeLine and decodeLine convert one row; full updates and patches
// share them so a cell field is mapped in exactly one place.
func encodeLine(line LineData) []*wirepb.CellData {
	cells := make([]*wirepb.CellData, 0, len(line))
	for _, cell := range line {
		cells = append(cells, &wirepb.CellData{
			Content: validUTF8(cell.Content),
			Width:   int32(cell.Width),
			Style:   encodeStyle(cell.Style),
			LinkId:  cell.LinkID,
		})
	}
	return cells
}

func decodeLine(cells []*wirepb.CellData) LineData {
	line := make(LineData, 0, len(cells))
	for _, cell := range cells {
		line = append(line, CellData{
			Content: cell.Content,
			Width:   int(cell.Width),
			Style:   decodeStyle(cell.Style),
			LinkID:  cell.LinkId,
		})
	}
	return line
}

func encodeMacros(macros []Macro) []*wirepb.Macro {
	pbMacros := make([]*wirepb.Macro, len(macros))
	for i, macro := range macros {
		steps := make([]*wirepb.MacroStep, len(macro.Steps))
		for j, step := range macro.Steps {
			steps[j] = &wirepb.MacroStep{
				Text:  validUTF8(step.Text),
				Key:   validUTF8(step.Key),
				Code:  validUTF8(step.Code),
				Ctrl:  step.Ctrl,
				Alt:   step.Alt,
				Shift: step.Shift,
			}
		}
		pbMacros[i] = &wirepb.Macro{
			Name:  validUTF8(macro.Name),
			Steps: steps,
		}
	}
	return pbMacros
}

func decodeMacros(pb []*wirepb.Macro) []Macro {
	macros := make([]Macro, len(pb))
	for i, macro := range pb {
		steps := make([]MacroStep, len(macro.Steps))
		for j, step := range macro.Steps {
			steps[j] = MacroStep{
				Text:  step.Text,
				Key:   step.Key,
				Code:  step.Code,
				Ctrl:  step.Ctrl,
				Alt:   step.Alt,
				Shift: step.Shift,
			}
		}
		macros[i] = Macro{
			Name:  macro.Name,
			Steps: steps,
		}
	}
	return macros
}

// Zero-valued styles, colours and keys encode as absent sub-messages and
// decode back to the zero value: on the wire, absence means zero.
func encodeColor(c ColorData) *wirepb.ColorData {
	if c == (ColorData{}) {
		return nil
	}
	return &wirepb.ColorData{Kind: wirepb.ColorKind(c.Kind), Index: uint32(c.Index), R: uint32(c.R), G: uint32(c.G), B: uint32(c.B), A: uint32(c.A)}
}

func decodeColor(c *wirepb.ColorData) ColorData {
	if c == nil {
		return ColorData{}
	}
	return ColorData{Kind: ColorKind(c.Kind), Index: uint8(c.Index), R: uint8(c.R), G: uint8(c.G), B: uint8(c.B), A: uint8(c.A)}
}

func encodeStyle(s StyleData) *wirepb.StyleData {
	if s == (StyleData{}) {
		return nil
	}
	return &wirepb.StyleData{Fg: encodeColor(s.Fg), Bg: encodeColor(s.Bg), UnderlineColor: encodeColor(s.UnderlineColor), Underline: uint32(s.Underline), Attrs: uint32(s.Attrs)}
}

func decodeStyle(s *wirepb.StyleData) StyleData {
	if s == nil {
		return StyleData{}
	}
	return StyleData{Fg: decodeColor(s.Fg), Bg: decodeColor(s.Bg), UnderlineColor: decodeColor(s.UnderlineColor), Underline: uint8(s.Underline), Attrs: uint8(s.Attrs)}
}

func encodeKey(k KeyData) *wirepb.KeyData {
	if k == (KeyData{}) {
		return nil
	}
	return &wirepb.KeyData{Text: validUTF8(k.Text), Mod: int32(k.Mod), Code: int32(k.Code), ShiftedCode: int32(k.ShiftedCode), BaseCode: int32(k.BaseCode), IsRepeat: k.IsRepeat}
}

func decodeKey(k *wirepb.KeyData) KeyData {
	if k == nil {
		return KeyData{}
	}
	return KeyData{Text: k.Text, Mod: int(k.Mod), Code: rune(k.Code), ShiftedCode: rune(k.ShiftedCode), BaseCode: rune(k.BaseCode), IsRepeat: k.IsRepeat}
}

func encodeTiming(t TimingStat) *wirepb.TimingStat {
	if t == (TimingStat{}) {
		return nil
	}
	return &wirepb.TimingStat{Count: t.Count, TotalNanos: t.TotalNanos, MaxNanos: t.MaxNanos}
}

func decodeTiming(t *wirepb.TimingStat) TimingStat {
	if t == nil {
		return TimingStat{}
	}
	return TimingStat{Count: t.Count, TotalNanos: t.TotalNanos, MaxNanos: t.MaxNanos}
}

func encodeClientTraffic(c ClientTraffic) *wirepb.ClientTraffic {
	return &wirepb.ClientTraffic{ClientId: int32(c.ClientID), Transport: validUTF8(c.Transport), ConnectedMillis: c.ConnectedMillis,
		FullUpdates: c.FullUpdates, RowPatches: c.RowPatches, ShiftPatches: c.ShiftPatches, ChangedRows: c.ChangedRows,
		ResyncRequests: c.ResyncRequests, SendFailures: c.SendFailures,
		Messages: c.Messages, PayloadBytes: c.PayloadBytes, PanePayloadBytes: c.PanePayloadBytes, WireBytes: c.WireBytes,
		Encode: encodeTiming(c.Encode)}
}

func decodeClientTraffic(c *wirepb.ClientTraffic) ClientTraffic {
	if c == nil {
		return ClientTraffic{}
	}
	return ClientTraffic{ClientID: int(c.ClientId), Transport: c.Transport, ConnectedMillis: c.ConnectedMillis,
		FullUpdates: c.FullUpdates, RowPatches: c.RowPatches, ShiftPatches: c.ShiftPatches, ChangedRows: c.ChangedRows,
		ResyncRequests: c.ResyncRequests, SendFailures: c.SendFailures,
		Messages: c.Messages, PayloadBytes: c.PayloadBytes, PanePayloadBytes: c.PanePayloadBytes, WireBytes: c.WireBytes,
		Encode: decodeTiming(c.Encode)}
}

func encodeKeyBindings(bindings []KeyBinding) []*wirepb.KeyBindingData {
	out := make([]*wirepb.KeyBindingData, 0, len(bindings))
	for _, b := range bindings {
		aliases := make([]string, len(b.Aliases))
		for i, a := range b.Aliases {
			aliases[i] = validUTF8(a)
		}
		out = append(out, &wirepb.KeyBindingData{
			ActionName:  validUTF8(b.ActionName),
			Key:         validUTF8(b.Key),
			Aliases:     aliases,
			Action:      int32(b.Action),
			Verb:        wirepb.VerbType(b.Verb),
			Scroll:      int32(b.Scroll),
			Pan:         int32(b.Pan),
			Column:      int32(b.Column),
			BarGroup:    validUTF8(b.BarGroup),
			Long:        validUTF8(b.Long),
			HelpGroup:   validUTF8(b.HelpGroup),
			HelpKey:     validUTF8(b.HelpKey),
			NeedsDetach: b.NeedsDetach,
			Essential:   b.Essential,
			NoRepeat:    b.NoRepeat,
		})
	}
	return out
}

func decodeKeyBindings(bindings []*wirepb.KeyBindingData) []KeyBinding {
	out := make([]KeyBinding, 0, len(bindings))
	for _, b := range bindings {
		aliases := make([]string, len(b.Aliases))
		copy(aliases, b.Aliases)
		out = append(out, KeyBinding{
			ActionName:  b.ActionName,
			Key:         b.Key,
			Aliases:     aliases,
			Action:      int(b.Action),
			Verb:        VerbType(b.Verb),
			Scroll:      int(b.Scroll),
			Pan:         int(b.Pan),
			Column:      int(b.Column),
			BarGroup:    b.BarGroup,
			Long:        b.Long,
			HelpGroup:   b.HelpGroup,
			HelpKey:     b.HelpKey,
			NeedsDetach: b.NeedsDetach,
			Essential:   b.Essential,
			NoRepeat:    b.NoRepeat,
		})
	}
	return out
}
